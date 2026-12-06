package platform

import (
	"encoding/json"
	"errors"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"

	"angelcloud/backend/internal/pbauth"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
)

const oauthIssuer = "https://angelbase.ai.id"
const oauthResourceMetadata = "/.well-known/oauth-protected-resource"
const oauthInternalPrefix = "ac_int_"

var oauthScopes = []string{"namespaces:read", "namespaces:write", "namespaces:delete"}

type oauthNamespaces struct {
	All bool     `json:"all_namespaces"`
	IDs []string `json:"namespaces"`
}

func oauthLevel(scopes []string) string {
	level := ""
	for i, scope := range oauthScopes {
		if !slices.Contains(scopes, scope) {
			break
		}
		level = accessLevels[i]
	}
	return level
}

func oauthNamespaceChoices(app core.App, user, _ *core.Record) (any, error) {
	records, err := app.FindRecordsByFilter("namespaces", "readers.id ?= {:user}", "slug", 0, 0, dbx.Params{"user": user.Id})
	if err != nil {
		return nil, err
	}
	type choice struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	out := make([]choice, 0, len(records))
	for _, record := range records {
		out = append(out, choice{record.Id, record.GetString("slug")})
	}
	return out, nil
}

// approveOAuthKey stores the approved namespaces and level on the connection's key. Every
// session of the connection uses them from its next request.
func approveOAuthKey(app core.App, user, client, connection *core.Record, decision pbauth.Decision) error {
	var selection oauthNamespaces
	if err := json.Unmarshal(decision.Data, &selection); err != nil || len(selection.IDs) > maxUserKeyNamespaces ||
		(!selection.All && len(selection.IDs) == 0) {
		return pbauth.InvalidDecision("Choose namespaces you are a member of.")
	}
	if selection.All {
		selection.IDs = nil
	}
	for _, id := range selection.IDs {
		namespace, err := app.FindRecordById("namespaces", id)
		if err != nil || !slices.Contains(namespace.GetStringSlice("readers"), user.Id) {
			return pbauth.InvalidDecision("Choose namespaces you are a member of.")
		}
	}
	level := oauthLevel(decision.Scopes)
	if level == "" || len(decision.Scopes) != levelRank(level) {
		return pbauth.InvalidDecision("Choose Read, Read + Write, or Read + Write + Delete.")
	}
	var key *core.Record
	if id := connection.GetString("key"); id != "" {
		existing, err := app.FindRecordById(apiKeysCollection, id)
		if err != nil {
			return err
		}
		key = existing
	} else {
		collection, err := app.FindCachedCollectionByNameOrId(apiKeysCollection)
		if err != nil {
			return err
		}
		key = core.NewRecord(collection)
		key.SetPassword(randomHex(32))
		key.Set("token_hash", randomHex(32))
	}
	key.Set("user", user.Id)
	key.Set("created_by", user.Id)
	key.Set("oauth_client", client.Id)
	key.Set("name", "OAuth "+client.Id)
	key.Set("level", level)
	key.Set("all_namespaces", selection.All)
	key.Set("namespaces", selection.IDs)
	if err := app.Save(key); err != nil {
		return err
	}
	connection.Set("key", key.Id)
	return app.Save(connection)
}

func (p *Platform) bindOAuthResources(se *core.ServeEvent) {
	r := newRoutes(se)
	for _, resource := range []string{"mcp", "api"} {
		scopes := oauthScopes
		if resource == "api" {
			scopes = oauthScopes[:1]
		}
		metadata := mcpauth.ProtectedResourceMetadataHandler(&oauthex.ProtectedResourceMetadata{
			Resource: p.oauthIssuer + "/" + resource, AuthorizationServers: []string{p.oauthIssuer},
			ScopesSupported: scopes, BearerMethodsSupported: []string{"header"},
			ResourceName:          "Angelbase",
			ResourceDocumentation: p.oauthIssuer + "/api/",
			ResourcePolicyURI:     p.oauthIssuer + "/privacy", ResourceTOSURI: p.oauthIssuer + "/tos",
		})
		serve := func(e *core.RequestEvent) error {
			metadata.ServeHTTP(e.Response, e.Request)
			return nil
		}
		r.GET(oauthResourceMetadata+"/"+resource, serve, publicAccess())
		// Some clients look for metadata at the root before the resource's path. MCP is the
		// resource they connect to, so the root describes it.
		if resource == "mcp" {
			r.GET(oauthResourceMetadata, serve, publicAccess())
		}
	}
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{
		Id: "oauthResource", Priority: apis.DefaultLoadAuthTokenMiddlewarePriority - 2,
		Func: p.authenticateOAuthResource,
	})
}

func (p *Platform) oauthChallenge(e *core.RequestEvent, resource, failure string) {
	challenge := "Bearer resource_metadata=\"" + p.oauthIssuer + oauthResourceMetadata + "/" + resource + "\""
	// MCP clients prefer a challenge's scope to the scopes listed in metadata.
	if resource == "api" {
		challenge += ", scope=\"namespaces:read\""
	}
	if failure != "" {
		challenge += ", error=\"" + failure + "\""
	}
	e.Response.Header().Set("WWW-Authenticate", challenge)
}

func (p *Platform) authenticateOAuthResource(e *core.RequestEvent) error {
	path := e.Request.URL.Path
	resource := "api"
	if path == mcpPath {
		resource = "mcp"
	} else if !strings.HasPrefix(path, "/api/") {
		return e.Next()
	}
	bearer := e.Request.Header.Get("Authorization")
	token, authentic := strings.CutPrefix(bearer, "Bearer ")
	raw := token
	internal := strings.HasPrefix(token, oauthInternalPrefix)
	if authentic && internal {
		host, _, err := net.SplitHostPort(e.Request.RemoteAddr)
		requestHost, _, hostErr := net.SplitHostPort(e.Request.Host)
		if err != nil || hostErr != nil || host != "127.0.0.1" || requestHost != "127.0.0.1" || resource != "api" {
			return e.UnauthorizedError("Invalid internal credential.", nil)
		}
		value, ok := p.oauthDelegation.Load(token)
		if !ok {
			return e.UnauthorizedError("Expired internal credential.", nil)
		}
		raw = value.(string)
	} else if !authentic || !strings.HasPrefix(token, "ac_oat_") {
		if resource == "mcp" && (bearer == "" || !strings.HasPrefix(strings.TrimPrefix(bearer, "Bearer "), apiKeyPrefix)) {
			p.oauthChallenge(e, resource, "")
		}
		return e.Next()
	}
	audience := resource
	if internal {
		audience = "mcp"
	}
	access, err := p.oauth.Access(e.App, raw, audience)
	if err != nil {
		p.oauthChallenge(e, resource, "invalid_token")
		return e.UnauthorizedError("Invalid access token.", nil)
	}
	key, err := e.App.FindRecordById(apiKeysCollection, access.KeyID)
	if err != nil || key.GetString("oauth_client") != access.ClientID || key.GetString("user") != access.UserID {
		p.oauthChallenge(e, resource, "invalid_token")
		return e.UnauthorizedError("The connection has no active key.", nil)
	}
	if err := applyOAuthLevel(key, access); err != nil {
		p.oauthChallenge(e, resource, "invalid_token")
		return e.UnauthorizedError("Invalid token permissions.", nil)
	}
	e.Request.Header.Del("Authorization")
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Auth = key
	if err := authorizeKeyRoute(e, key); err != nil {
		if levelRank(key.GetString("level")) != 0 {
			p.oauthChallenge(e, resource, "insufficient_scope")
		}
		return err
	}
	if resource == "mcp" {
		delegation := oauthInternalPrefix + randomHex(32)
		p.oauthDelegation.Store(delegation, raw)
		defer p.oauthDelegation.Delete(delegation)
		e.Set(mcpAPIKey, delegation)
	}
	touchAPIKey(e.App, key)
	return e.Next()
}

// applyOAuthLevel lowers the key's level, for this request, to the token's scopes. A session
// keeps the level it was issued even after another session of the connection approves a higher
// one. Collection rules read the stored key, so this narrowing relies on the Go checks that every
// write passes first: authorizeKeyRoute for routes and authorizeKeyRecords for records. Reads
// need only Read, which every token has.
func applyOAuthLevel(key *core.Record, access pbauth.Access) error {
	level := oauthLevel(access.Scopes)
	if level == "" {
		return errors.New("the grant has no read scope")
	}
	if levelRank(level) < levelRank(key.GetString("level")) {
		key.Set("level", level)
	}
	return nil
}

func (p *Platform) oauthIdentityClaims(user *core.Record, scopes []string) map[string]any {
	claims := map[string]any{}
	if slices.Contains(scopes, "profile") {
		claims["name"] = user.GetString("name")
		claims["preferred_username"] = user.GetString("handle")
		if avatar := user.GetString("avatar"); avatar != "" {
			claims["picture"] = p.oauthIssuer + "/api/files/" + user.Collection().Id + "/" + user.Id + "/" + avatar
		}
	}
	if slices.Contains(scopes, "email") {
		claims["email"] = user.Email()
		claims["email_verified"] = user.Verified()
	}
	return claims
}

func oauthCIMDHosts(app core.App) []string {
	record, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.cimd_hosts'")
	if err != nil {
		return nil
	}
	var hosts []string
	if err := record.UnmarshalJSONField("value", &hosts); err != nil {
		return nil
	}
	return hosts
}

// oauthDCRClients reads oauth.dcr_clients: who may register as an OAuth client by itself, and
// for which callbacks.
func oauthDCRClients(app core.App) []pbauth.DCREntry {
	record, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.dcr_clients'")
	if err != nil {
		return nil
	}
	var entries []pbauth.DCREntry
	if err := record.UnmarshalJSONField("value", &entries); err != nil {
		return nil
	}
	return entries
}

func oauthIdentityEnabled(app core.App) bool {
	record, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.oidc_enabled'")
	if err != nil {
		return false
	}
	var enabled bool
	return record.UnmarshalJSONField("value", &enabled) == nil && enabled
}

func configuredOAuthIssuer() string {
	raw := os.Getenv("ANGELBASE_OAUTH_ISSUER")
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Path == "" &&
		u.Fragment == "" && u.RawQuery == "" && !u.ForceQuery {
		return raw
	}
	return oauthIssuer
}
