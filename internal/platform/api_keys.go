package platform

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"angelcloud/backend/internal/platformkey"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
)

// A namespace API key is a namespace credential. It holds one access level and acts as
// itself: it has no user and no role. Owners and admins manage a namespace's keys on its
// Secrets page. A user API key belongs to a user, who manages it on the Profile page; see
// user_api_keys.go. A request with either kind is checked against the route's or
// collection's declaration before it runs; see access.go and collection_access.go.

const apiKeyPrefix = "ac_key_"

// Last-use times are written at most this often per key.
const apiKeyUseInterval = time.Minute

type apiKeyInfo struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Namespace     string   `json:"namespace,omitempty"`
	AllNamespaces bool     `json:"all_namespaces,omitempty"`
	Namespaces    []string `json:"namespaces,omitempty"`
	Level         string   `json:"level"`
	Preview       string   `json:"preview,omitempty"`
	CreatedBy     string   `json:"created_by,omitempty"`
	Created       string   `json:"created"`
	LastUsedAt    string   `json:"last_used_at,omitempty"`
}

func apiKeyMetadata(key *core.Record) apiKeyInfo {
	info := apiKeyInfo{
		ID: key.Id, Name: key.GetString("name"), Namespace: key.GetString("namespace"), Level: key.GetString("level"),
		CreatedBy: key.GetString("created_by"), Created: key.GetString("created"), LastUsedAt: key.GetString("last_used_at"),
	}
	if isUserKey(key) {
		info.AllNamespaces = key.GetBool("all_namespaces")
		info.Namespaces = key.GetStringSlice("namespaces")
		if info.Namespaces == nil {
			info.Namespaces = []string{}
		}
	}
	if suffix := key.GetString("suffix"); suffix != "" {
		info.Preview = apiKeyPrefix + key.Id[:5] + "…" + suffix
	}
	return info
}

func (p *Platform) bindAPIKeys(se *core.ServeEvent) {
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{
		Id: "namespaceAPIKey", Priority: apis.DefaultLoadAuthTokenMiddlewarePriority - 1, Func: authenticateAPIKey,
	})
	r := newRoutes(se)
	r.GET("/api/namespaces/{id}/api-keys", listAPIKeys, userOnly())
	r.POST("/api/namespaces/{id}/api-keys", requireApproved(createAPIKey), userOnly().logs("api_key.created")).Bind(apis.BodyLimit(4096))
	r.PATCH("/api/namespaces/{id}/api-keys/{key}", requireApproved(updateAPIKey), userOnly().logs("api_key.updated")).Bind(apis.BodyLimit(4096))
	r.DELETE("/api/namespaces/{id}/api-keys/{key}", requireApproved(revokeAPIKey), userOnly().logs("api_key.revoked"))
}

// keyNamespace is the namespace in the path, for a user who may manage its keys: an owner
// or admin. Anyone else gets not found.
func keyNamespace(e *core.RequestEvent) (*core.Record, error) {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "admins") {
		return nil, e.NotFoundError("Namespace not found.", nil)
	}
	return ns, nil
}

func namespaceKey(e *core.RequestEvent, ns *core.Record) (*core.Record, error) {
	key, err := e.App.FindRecordById(apiKeysCollection, e.Request.PathValue("key"))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && key.GetString("namespace") != ns.Id) {
		return nil, e.NotFoundError("API key not found.", nil)
	}
	return key, err
}

func listAPIKeys(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	ns, err := keyNamespace(e)
	if err != nil {
		return err
	}
	keys, err := e.App.FindRecordsByFilter(apiKeysCollection, "namespace = {:ns}", "-created,-id", 0, 0, dbx.Params{"ns": ns.Id})
	if err != nil {
		return err
	}
	out := make([]apiKeyInfo, 0, len(keys))
	for _, key := range keys {
		out = append(out, apiKeyMetadata(key))
	}
	return e.JSON(http.StatusOK, out)
}

type apiKeyBody struct {
	Name  *string `json:"name"`
	Level *string `json:"level"`
}

func applyAPIKeyBody(e *core.RequestEvent, key *core.Record, body apiKeyBody) error {
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, isControl) {
			return e.BadRequestError("Enter an API key name of 1 to 64 characters.", nil)
		}
		key.Set("name", name)
	}
	if body.Level != nil {
		if !slices.Contains(accessLevels, *body.Level) {
			return e.BadRequestError("Choose Read, Read + Write, or Read + Write + Delete access.", nil)
		}
		key.Set("level", *body.Level)
	}
	return nil
}

func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

func createAPIKey(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	ns, err := keyNamespace(e)
	if err != nil {
		return err
	}
	var body apiKeyBody
	if err := e.BindBody(&body); err != nil || body.Name == nil || body.Level == nil {
		return e.BadRequestError("Name the API key and choose its access.", nil)
	}
	collection, err := e.App.FindCachedCollectionByNameOrId(apiKeysCollection)
	if err != nil {
		return err
	}
	key := core.NewRecord(collection)
	if err := applyAPIKeyBody(e, key, body); err != nil {
		return err
	}
	token, err := newAPIKeyToken(e, key)
	if err != nil {
		return err
	}
	key.Set("namespace", ns.Id)
	key.Set("created_by", principalUserID(e.Auth))
	if err := saveNewAPIKey(e, key); err != nil {
		return err
	}
	return e.JSON(http.StatusCreated, struct {
		apiKeyInfo
		Token string `json:"token"`
	}{apiKeyMetadata(key), token})
}

// newAPIKeyToken gives a new key its ID and returns its token, which is shown only once.
func newAPIKeyToken(e *core.RequestEvent, key *core.Record) (string, error) {
	hashKey, err := platformkey.APIKeyHashKey(e.App.DataDir())
	if err != nil {
		return "", e.InternalServerError("Could not create API key.", err)
	}
	key.Id = security.RandomStringWithAlphabet(core.DefaultIdLength, core.DefaultIdAlphabet)
	secret := randomHex(32)
	token := apiKeyPrefix + key.Id + "." + secret
	key.Set("token_hash", apiKeyHash(hashKey, token))
	key.Set("suffix", secret[len(secret)-4:])
	return token, nil
}

func saveNewAPIKey(e *core.RequestEvent, key *core.Record) error {
	// Auth records need a password. Nothing signs in with it: password auth is off.
	key.SetPassword(randomHex(32))
	return e.App.Save(key)
}

func updateAPIKey(e *core.RequestEvent) error {
	ns, err := keyNamespace(e)
	if err != nil {
		return err
	}
	key, err := namespaceKey(e, ns)
	if err != nil {
		return err
	}
	var body apiKeyBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid API key change.", nil)
	}
	if err := applyAPIKeyBody(e, key, body); err != nil {
		return err
	}
	if err := e.App.Save(key); err != nil {
		return err
	}
	return e.JSON(http.StatusOK, apiKeyMetadata(key))
}

func revokeAPIKey(e *core.RequestEvent) error {
	ns, err := keyNamespace(e)
	if err != nil {
		return err
	}
	key, err := namespaceKey(e, ns)
	if err != nil {
		return err
	}
	if err := e.App.Delete(key); err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}

func apiKeyHash(hashKey []byte, token string) string {
	mac := hmac.New(sha256.New, hashKey)
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

// apiKeyUsable says why a key can't act: its namespace is gone, or the account a personal
// namespace belongs to is disabled. A user key stops while its user is not approved.
func apiKeyUsable(app core.App, key *core.Record) error {
	if isUserKey(key) {
		if clientID := key.GetString("oauth_client"); clientID != "" {
			client, err := app.FindRecordById("oauth_clients", clientID)
			if err != nil || client.GetBool("disabled") {
				return errors.New("the OAuth client is disabled")
			}
			connection, err := app.FindFirstRecordByData("oauth_connections", "key", key.Id)
			if err != nil || connection.GetBool("revoked") || connection.GetString("user") != key.GetString("user") {
				return errors.New("the OAuth connection is revoked")
			}
		}
		user, err := app.FindRecordById("users", key.GetString("user"))
		if err != nil || !user.GetBool("approved") {
			return errors.New("the key's account is disabled")
		}
		return nil
	}
	ns, err := app.FindRecordById("namespaces", key.GetString("namespace"))
	if err != nil {
		return errors.New("the key's namespace no longer exists")
	}
	if owner := ns.GetString("personal_for"); owner != "" {
		user, err := app.FindRecordById("users", owner)
		if err != nil || !user.GetBool("approved") {
			return errors.New("the namespace's account is disabled")
		}
	}
	return nil
}

// authenticateAPIKey makes a valid key the request's auth record and checks the request
// against the route's declaration. Other requests pass through to PocketBase's own auth.
func authenticateAPIKey(e *core.RequestEvent) error {
	token := e.Request.Header.Get("Authorization")
	if len(token) > 7 && strings.EqualFold(token[:7], "Bearer ") {
		token = token[7:]
	}
	payload, isKey := strings.CutPrefix(token, apiKeyPrefix)
	if !isKey {
		return e.Next()
	}
	e.Request.Header.Del("Authorization")
	e.Response.Header().Set("Cache-Control", "no-store")
	id, secret, ok := strings.Cut(payload, ".")
	if !ok || len(id) != core.DefaultIdLength || len(secret) != 64 {
		return e.UnauthorizedError("Invalid API key.", nil)
	}
	key, err := e.App.FindRecordById(apiKeysCollection, id)
	if errors.Is(err, sql.ErrNoRows) {
		return e.UnauthorizedError("Invalid API key.", nil)
	}
	if err != nil {
		return e.InternalServerError("Could not verify API key.", err)
	}
	hashKey, err := platformkey.APIKeyHashKey(e.App.DataDir())
	if err != nil {
		return e.InternalServerError("Could not verify API key.", err)
	}
	if !hmac.Equal([]byte(key.GetString("token_hash")), []byte(apiKeyHash(hashKey, token))) {
		return e.UnauthorizedError("Invalid API key.", nil)
	}
	if apiKeyUsable(e.App, key) != nil {
		return e.UnauthorizedError("Invalid API key.", nil)
	}
	e.Auth = key
	if err := authorizeKeyRoute(e, key); err != nil {
		return err
	}
	if e.Request.Pattern == "POST "+mcpPath || e.Request.Pattern == "GET "+mcpPath {
		e.Set(mcpAPIKey, token)
	}
	touchAPIKey(e.App, key)
	return e.Next()
}

// touchAPIKey records when a key was last used, without hooks or activity.
func touchAPIKey(app core.App, key *core.Record) {
	now := time.Now().UTC()
	if last := key.GetDateTime("last_used_at"); !last.IsZero() && now.Sub(last.Time()) < apiKeyUseInterval {
		return
	}
	_, err := app.DB().Update(apiKeysCollection, dbx.Params{"last_used_at": now.Format("2006-01-02 15:04:05.000Z")}, dbx.HashExp{"id": key.Id}).Execute()
	if err != nil {
		app.Logger().Warn("recording API key use", "key", key.Id, "error", err)
	}
}
