package platform

import (
	"database/sql"
	"errors"
	"net/http"
	"slices"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// User API keys belong to the signed-in user, who manages them on the Profile page. A key
// reaches all of the user's namespaces, including ones joined later, or a chosen set. In each
// it acts with the lower of its level and the user's current role, and never with superadmin
// access. These routes change account credentials, not namespace resources, so they record
// no namespace activity.

// maxUserKeyNamespaces bounds a key's chosen namespaces.
const maxUserKeyNamespaces = 100

func bindUserAPIKeys(se *core.ServeEvent) {
	r := newRoutes(se)
	r.GET("/api/account/api-keys", listUserAPIKeys, userOnly())
	r.POST("/api/account/api-keys", requireApproved(createUserAPIKey), userOnly()).Bind(apis.BodyLimit(16384))
	r.PATCH("/api/account/api-keys/{key}", requireApproved(updateUserAPIKey), userOnly()).Bind(apis.BodyLimit(16384))
	r.DELETE("/api/account/api-keys/{key}", revokeUserAPIKey, userOnly())
}

func userAPIKey(e *core.RequestEvent) (*core.Record, error) {
	key, err := e.App.FindRecordById(apiKeysCollection, e.Request.PathValue("key"))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (key.GetString("user") != e.Auth.Id || key.GetString("oauth_client") != "")) {
		return nil, e.NotFoundError("API key not found.", nil)
	}
	return key, err
}

func listUserAPIKeys(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	keys, err := e.App.FindRecordsByFilter(apiKeysCollection, "user = {:user} && oauth_client = ''", "-created,-id", 0, 0, dbx.Params{"user": e.Auth.Id})
	if err != nil {
		return err
	}
	out := make([]apiKeyInfo, 0, len(keys))
	for _, key := range keys {
		out = append(out, apiKeyMetadata(key))
	}
	return e.JSON(http.StatusOK, out)
}

type userAPIKeyBody struct {
	apiKeyBody
	AllNamespaces *bool     `json:"all_namespaces"`
	Namespaces    *[]string `json:"namespaces"`
}

// applyUserAPIKeyBody sets a user key's name, level, and namespaces. Each chosen namespace
// must be one the user is a member of now.
func applyUserAPIKeyBody(e *core.RequestEvent, key *core.Record, body userAPIKeyBody) error {
	if err := applyAPIKeyBody(e, key, body.apiKeyBody); err != nil {
		return err
	}
	if body.AllNamespaces != nil {
		key.Set("all_namespaces", *body.AllNamespaces)
	}
	if body.Namespaces != nil {
		chosen := []string{}
		for _, id := range *body.Namespaces {
			if slices.Contains(chosen, id) {
				continue
			}
			ns, err := e.App.FindRecordById("namespaces", id)
			if err != nil || !slices.Contains(ns.GetStringSlice("readers"), e.Auth.Id) {
				return e.BadRequestError("Choose namespaces you are a member of.", nil)
			}
			chosen = append(chosen, id)
		}
		if len(chosen) > maxUserKeyNamespaces {
			return e.BadRequestError("Choose at most 100 namespaces, or all of them.", nil)
		}
		key.Set("namespaces", chosen)
	}
	if key.GetBool("all_namespaces") {
		key.Set("namespaces", []string{})
	} else if len(key.GetStringSlice("namespaces")) == 0 {
		return e.BadRequestError("Choose at least one namespace, or all of them.", nil)
	}
	return nil
}

func createUserAPIKey(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	var body userAPIKeyBody
	if err := e.BindBody(&body); err != nil || body.Name == nil || body.Level == nil || (body.AllNamespaces == nil && body.Namespaces == nil) {
		return e.BadRequestError("Name the API key and choose its access and namespaces.", nil)
	}
	collection, err := e.App.FindCachedCollectionByNameOrId(apiKeysCollection)
	if err != nil {
		return err
	}
	key := core.NewRecord(collection)
	key.Set("user", e.Auth.Id)
	if err := applyUserAPIKeyBody(e, key, body); err != nil {
		return err
	}
	token, err := newAPIKeyToken(e, key)
	if err != nil {
		return err
	}
	key.Set("created_by", e.Auth.Id)
	if err := saveNewAPIKey(e, key); err != nil {
		return err
	}
	return e.JSON(http.StatusCreated, struct {
		apiKeyInfo
		Token string `json:"token"`
	}{apiKeyMetadata(key), token})
}

func updateUserAPIKey(e *core.RequestEvent) error {
	key, err := userAPIKey(e)
	if err != nil {
		return err
	}
	var body userAPIKeyBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid API key change.", nil)
	}
	if err := applyUserAPIKeyBody(e, key, body); err != nil {
		return err
	}
	if err := e.App.Save(key); err != nil {
		return err
	}
	return e.JSON(http.StatusOK, apiKeyMetadata(key))
}

// revokeUserAPIKey is open to unapproved users too, so a disabled account can still clean up.
func revokeUserAPIKey(e *core.RequestEvent) error {
	key, err := userAPIKey(e)
	if err != nil {
		return err
	}
	if err := e.App.Delete(key); err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}
