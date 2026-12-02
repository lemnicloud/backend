// Package pbauth implements the PocketBase-backed OAuth authorization server.
package pbauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/internal/platformkey"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const (
	requestCollection    = "oauth_requests"
	connectionCollection = "oauth_connections"
	sessionCollection    = "oauth_sessions"
	tokenCollection      = "oauth_tokens"

	requestLifetime = 10 * time.Minute
	codeLifetime    = time.Minute
	accessLifetime  = time.Hour
	refreshIdle     = 30 * 24 * time.Hour
	refreshMax      = 365 * 24 * time.Hour

	// maxState bounds the state parameter. OAuth sets no limit, and Gemini sends over 1 KB.
	maxState = 4096
)

type Config struct {
	Issuer     string
	Users      string
	ConsentURL string
	Resources  map[string]string
	Scopes     []string
	Approved   func(*core.Record) bool
	// Approve runs in the approval transaction for namespace access. The connection's choices
	// apply to every session of the connection, so it keeps no per-session state.
	Approve   func(core.App, *core.Record, *core.Record, *core.Record, Decision) error
	Choices   func(core.App, *core.Record, *core.Record) (any, error)
	Claims    func(*core.Record, []string) map[string]any
	CIMDHosts func(core.App) []string
	// DCRClients lists the callbacks clients may register for themselves. Without entries,
	// dynamic registration is off.
	DCRClients func(core.App) []DCREntry
	// RegisterLimit rate limits registrations by key: "address:<ip>", then "entry:<name>".
	RegisterLimit   func(key string) time.Duration
	IdentityEnabled func(core.App) bool
	Limit           func(address, client string) time.Duration
}

type Decision struct {
	Approve *bool           `json:"approve"`
	Scopes  []string        `json:"scopes"`
	Data    json.RawMessage `json:"data"`
}

type Provider struct {
	config Config
	// fetch reads a client ID metadata document. Tests replace it.
	fetch func(context.Context, *url.URL) (clientDocument, error)
	// refreshed holds when each CIMD client's document was last fetched again.
	refreshed sync.Map
}

func Register(app core.App, config Config) *Provider {
	bindClients(app)
	p := &Provider{config: config, fetch: fetchCIMD}
	p.bindLoginProof(app)
	app.Cron().MustAdd("cleanupOAuth", "27 * * * *", func() {
		if err := cleanupOAuth(app); err != nil {
			app.Logger().Warn("OAuth state cleanup failed", "error", err)
		}
	})
	return p
}

type protocolError string

type decisionError string

func (err decisionError) Error() string { return string(err) }

// InvalidDecision reports an invalid user selection from the consent screen.
func InvalidDecision(message string) error { return decisionError(message) }

func (e protocolError) Error() string { return string(e) }

const (
	invalidRequest protocolError = "invalid_request"
	invalidClient  protocolError = "invalid_client"
	invalidGrant   protocolError = "invalid_grant"
	invalidScope   protocolError = "invalid_scope"
	invalidTarget  protocolError = "invalid_target"
)

func oauthError(e *core.RequestEvent, err error) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	var decision decisionError
	if errors.As(err, &decision) {
		return e.JSON(http.StatusBadRequest, map[string]string{"error": string(invalidScope), "error_description": decision.Error()})
	}
	var code protocolError
	if !errors.As(err, &code) {
		return e.JSON(http.StatusInternalServerError, map[string]string{"error": "server_error"})
	}
	status := http.StatusBadRequest
	if code == invalidClient && strings.HasPrefix(strings.ToLower(e.Request.Header.Get("Authorization")), "basic ") {
		status = http.StatusUnauthorized
		e.Response.Header().Set("WWW-Authenticate", `Basic realm="oauth"`)
	}
	return e.JSON(status, map[string]string{"error": string(code)})
}

type digester []byte

func digestKey(app core.App) (digester, error) {
	return platformkey.OAuthTokenHashKey(app.DataDir())
}

func (key digester) digest(kind, value string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(kind + "\x00" + value))
	return hex.EncodeToString(mac.Sum(nil))
}

func newRecord(app core.App, collection string) (*core.Record, error) {
	c, err := app.FindCachedCollectionByNameOrId(collection)
	if err != nil {
		return nil, err
	}
	return core.NewRecord(c), nil
}

func readList(record *core.Record, field string) ([]string, error) {
	var values []string
	err := record.UnmarshalJSONField(field, &values)
	return values, err
}

func intersect(items, allowed []string) []string {
	result := make([]string, 0, len(items))
	for _, value := range items {
		if slices.Contains(allowed, value) && !slices.Contains(result, value) {
			result = append(result, value)
		}
	}
	return result
}

func (p *Provider) accountActive(user *core.Record) bool {
	return user != nil && user.Collection().Name == p.config.Users && (p.config.Approved == nil || p.config.Approved(user))
}

func (p *Provider) resourceNames(values []string, allowed []string) ([]string, error) {
	if len(values) == 0 && len(allowed) == 1 {
		return slices.Clone(allowed), nil
	}
	result := make([]string, 0, len(values))
	for _, uri := range values {
		name := ""
		for _, candidate := range allowed {
			if p.config.Resources[candidate] == uri && uri != "" {
				name = candidate
				break
			}
		}
		if name == "" || slices.Contains(result, name) {
			return nil, invalidTarget
		}
		result = append(result, name)
	}
	return result, nil
}

func validParams(values url.Values) bool {
	for name, list := range values {
		if name != "resource" && len(list) != 1 {
			return false
		}
	}
	return true
}

func (p *Provider) Metadata(e *core.RequestEvent) error {
	metadata := map[string]any{
		"issuer": p.config.Issuer, "authorization_endpoint": p.config.Issuer + "/oauth/authorize",
		"token_endpoint": p.config.Issuer + "/oauth/token", "revocation_endpoint": p.config.Issuer + "/oauth/revoke",
		"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
		"code_challenge_methods_supported": []string{"S256"}, "scopes_supported": p.config.Scopes,
		"token_endpoint_auth_methods_supported":          []string{"none", "client_secret_basic", "client_secret_post"},
		"revocation_endpoint_auth_methods_supported":     []string{"none", "client_secret_basic", "client_secret_post"},
		"authorization_response_iss_parameter_supported": true,
	}
	if p.config.CIMDHosts != nil && len(p.config.CIMDHosts(e.App)) != 0 {
		metadata["client_id_metadata_document_supported"] = true
	}
	if len(p.dcrEntries(e.App)) != 0 {
		metadata["registration_endpoint"] = p.config.Issuer + "/oauth/register"
	}
	return e.JSON(http.StatusOK, metadata)
}

func consentResponse(e *core.RequestEvent, callback string) error {
	return e.JSON(http.StatusOK, map[string]string{"redirect_uri": callback})
}

func callbackURL(uri, issuer, state, code, denial string) string {
	u, _ := url.Parse(uri)
	params := url.Values{"iss": {issuer}}
	if state != "" {
		params.Set("state", state)
	}
	if denial != "" {
		params.Set("error", denial)
	} else {
		params.Set("code", code)
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += params.Encode()
	return u.String()
}

func decodeDecision(e *core.RequestEvent, out any) bool {
	d := json.NewDecoder(e.Request.Body)
	d.DisallowUnknownFields()
	return d.Decode(out) == nil && d.Decode(new(any)) == io.EOF
}
