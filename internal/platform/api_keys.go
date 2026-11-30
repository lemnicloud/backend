package platform

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
)

const apiKeyPrefix = "ac_key_"
const apiKeyActorID = "apiKeyActorID"
const apiKeyNamespace = "apiKeyNamespace"

// Each permission includes the ones before it.
var apiKeyPermissions = []string{"read", "deploy", "write", "delete"}

func managesResources(permission string) bool {
	return permission == "write" || permission == "delete"
}

type apiKeyInfo struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Namespace  string `json:"namespace"`
	Permission string `json:"permission"`
	Created    string `json:"created"`
	Preview    string `json:"preview"`
}

func apiKeyMetadata(key *core.Record) apiKeyInfo {
	return apiKeyInfo{
		ID: key.Id, Name: key.GetString("name"), Namespace: key.GetString("namespace"),
		Permission: key.GetString("permission"), Created: key.GetString("created"),
		Preview: apiKeyPrefix + key.Id[:min(5, len(key.Id))] + "…" + key.GetString("suffix"),
	}
}

func bindAPIKeys(se *core.ServeEvent) {
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{
		Id: "personalAPIKey", Priority: apis.DefaultLoadAuthTokenMiddlewarePriority - 1, Func: authenticateAPIKey,
	})
	keys := se.Router.Group("/api/account/keys").Bind(apis.RequireAuth("users"))
	keys.GET("", listAPIKeys)
	keys.POST("", requireApproved(createAPIKey)).Bind(apis.BodyLimit(4096))
	keys.DELETE("/{key}", revokeAPIKey)
}

func bindAPIKeyRecordWrites(app core.App) {
	guard := &hook.Handler[*core.RecordRequestEvent]{Priority: -100, Func: checkAPIKeyRecordWrite}
	app.OnRecordCreateRequest(userWritableCollections...).Bind(guard)
	app.OnRecordUpdateRequest(userWritableCollections...).Bind(guard)
}

func listAPIKeys(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	keys, err := e.App.FindRecordsByFilter("api_keys", "owner = {:owner}", "-created,-id", 0, 0, dbx.Params{"owner": e.Auth.Id})
	if err != nil {
		return e.InternalServerError("Could not list API keys.", err)
	}
	result := make([]apiKeyInfo, 0, len(keys))
	for _, key := range keys {
		result = append(result, apiKeyMetadata(key))
	}
	return e.JSON(http.StatusOK, result)
}

func createAPIKey(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	var body struct {
		Name       string `json:"name"`
		Namespace  string `json:"namespace"`
		Permission string `json:"permission"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid API key request.", nil)
	}
	name := strings.TrimSpace(body.Name)
	if name == "" || utf8.RuneCountInString(name) > 64 {
		return e.BadRequestError("Enter an API key name of 1 to 64 characters.", nil)
	}
	if !slices.Contains(apiKeyPermissions, body.Permission) {
		return e.BadRequestError("Choose Read, Read + Write, Manage resources, or Manage and delete permission.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", body.Namespace)
	if err != nil || !hasNamespaceAccess(e.App, ns, e.Auth.Id, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	if body.Permission != "read" && !hasNamespaceAccess(e.App, ns, e.Auth.Id, "writers") {
		return e.ForbiddenError("Keys that deploy or change resources require write access to the namespace.", nil)
	}
	collection, err := e.App.FindCachedCollectionByNameOrId("api_keys")
	if err != nil {
		return e.InternalServerError("Could not create API key.", err)
	}
	key := core.NewRecord(collection)
	key.Id = security.RandomStringWithAlphabet(core.DefaultIdLength, core.DefaultIdAlphabet)
	secret := randomHex(32)
	token := apiKeyPrefix + key.Id + "." + secret
	key.Set("owner", e.Auth.Id)
	key.Set("namespace", ns.Id)
	key.Set("permission", body.Permission)
	key.Set("name", name)
	key.Set("token_hash", apiKeyHash(e.Auth, token))
	key.Set("suffix", secret[len(secret)-4:])
	if err := e.App.Save(key); err != nil {
		return e.InternalServerError("Could not create API key.", err)
	}
	return e.JSON(http.StatusCreated, struct {
		apiKeyInfo
		Token string `json:"token"`
	}{apiKeyMetadata(key), token})
}

func revokeAPIKey(e *core.RequestEvent) error {
	key, err := e.App.FindRecordById("api_keys", e.Request.PathValue("key"), func(query *dbx.SelectQuery) error {
		query.AndWhere(dbx.HashExp{"owner": e.Auth.Id})
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return e.NotFoundError("API key not found.", nil)
	}
	if err != nil {
		return e.InternalServerError("Could not load API key.", err)
	}
	if err := e.App.Delete(key); err != nil {
		return e.InternalServerError("Could not revoke API key.", err)
	}
	return e.NoContent(http.StatusNoContent)
}

func apiKeyHash(owner *core.Record, token string) string {
	// PocketBase rotates the owner's token key on password changes.
	mac := hmac.New(sha256.New, []byte(owner.TokenKey()))
	mac.Write([]byte(token))
	return hex.EncodeToString(mac.Sum(nil))
}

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
	key, err := e.App.FindRecordById("api_keys", id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e.UnauthorizedError("Invalid API key.", nil)
		}
		return e.InternalServerError("Could not verify API key.", err)
	}
	owner, err := e.App.FindRecordById("users", key.GetString("owner"))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return e.UnauthorizedError("Invalid API key.", nil)
		}
		return e.InternalServerError("Could not verify API key owner.", err)
	}
	if !owner.GetBool("approved") || !hmac.Equal([]byte(key.GetString("token_hash")), []byte(apiKeyHash(owner, token))) {
		return e.UnauthorizedError("Invalid API key.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", key.GetString("namespace"))
	if err != nil || !hasNamespaceAccess(e.App, ns, owner.Id, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	if err := authorizeAPIKey(e, key.GetString("permission"), ns, owner.Id); err != nil {
		return err
	}
	e.Auth = owner
	e.Set(apiKeyActorID, key.Id)
	e.Set(apiKeyNamespace, ns.Id)
	return e.Next()
}

func authorizeAPIKey(e *core.RequestEvent, permission string, ns *core.Record, ownerID string) error {
	namespace := ns.Id
	id := e.Request.PathValue("id")
	switch e.Request.Pattern {
	case "GET /api/collections/{collection}/records", "GET /api/collections/{collection}/records/{id}":
		return authorizeAPIKeyRecordRead(e, permission, namespace, id)
	case "GET /api/namespaces/{id}/usage", "GET /api/namespaces/{id}/activity", "GET /api/namespaces/{id}/latest-deployments":
		if id != namespace {
			return e.NotFoundError("Namespace not found.", nil)
		}
		return nil
	case "POST /api/services/{id}/deploy":
		if permission == "read" {
			return e.ForbiddenError("This API key has read permission.", nil)
		}
		fallthrough
	case "GET /api/services/{id}/releases/{release}/build-log":
		record, err := e.App.FindRecordById("services", id)
		if err != nil || record.GetString("namespace") != namespace {
			return e.NotFoundError("Service not found.", nil)
		}
		return nil
	}
	if managesResources(permission) {
		return authorizeResourceKey(e, permission, ns, ownerID)
	}
	return e.ForbiddenError("This endpoint does not accept API keys.", nil)
}

func authorizeAPIKeyRecordRead(e *core.RequestEvent, permission, namespace, id string) error {
	collection, err := e.App.FindCachedCollectionByNameOrId(e.Request.PathValue("collection"))
	if err != nil {
		return e.NotFoundError("Collection not found.", nil)
	}
	field := "namespace"
	switch collection.Name {
	case "namespaces":
		field = "id"
	case "services", "releases", "deployments":
	case "networks", "volumes", "namespace_members", "domains", "service_routes":
		if !managesResources(permission) {
			return e.ForbiddenError("Manage resources permission is required for this collection.", nil)
		}
	default:
		return e.ForbiddenError("This collection does not accept API keys.", nil)
	}

	query := e.Request.URL.Query()
	for param := range query {
		// Arbitrary filters, sorts and expansions can traverse relations outside the key's namespace.
		if id != "" || (param != "page" && param != "perPage" && param != "skipTotal") {
			return e.BadRequestError("API key record reads support only list pagination parameters.", nil)
		}
	}
	if id != "" {
		record, err := e.App.FindRecordById(collection, id)
		if err != nil || record.GetString(field) != namespace {
			return e.NotFoundError("Record not found.", nil)
		}
		return nil
	}
	query.Set("filter", fmt.Sprintf("%s = %q", field, namespace))
	query.Set("sort", "id")
	e.Request.URL.RawQuery = query.Encode()
	return nil
}
