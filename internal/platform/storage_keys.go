package platform

import (
	"crypto/rand"
	"encoding/hex"
	"slices"
	"sync"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

type cachedStorageKey struct {
	id, namespace, secret string
}

type storageKeyCache struct {
	mu   sync.RWMutex
	byID map[string]cachedStorageKey
}

func (c *storageKeyCache) get(id string) (cachedStorageKey, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	k, ok := c.byID[id]
	return k, ok
}

func (c *storageKeyCache) put(k cachedStorageKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = map[string]cachedStorageKey{}
	}
	c.byID[k.id] = k
}

func (c *storageKeyCache) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byID, id)
}

func (p *Platform) bindStorageKeyRoutes(se *core.ServeEvent) {
	se.Router.POST("/api/namespaces/{id}/storage-keys", requireVerified(p.createStorageKey)).Bind(apis.RequireAuth("users"))
	se.Router.GET("/api/namespaces/{id}/storage-keys", p.listStorageKeys).Bind(apis.RequireAuth("users"))
	se.Router.DELETE("/api/namespaces/{id}/storage-keys/{key}", requireVerified(p.deleteStorageKey)).Bind(apis.RequireAuth("users"))
}

func (p *Platform) namespaceAdmin(e *core.RequestEvent) (*core.Record, error) {
	ns, err := p.app.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !slices.Contains(ns.GetStringSlice("admins"), e.Auth.Id) {
		return nil, apis.NewNotFoundError("Namespace not found.", nil)
	}
	return ns, nil
}

func (p *Platform) createStorageKey(e *core.RequestEvent) error {
	ns, err := p.namespaceAdmin(e)
	if err != nil {
		return err
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := e.BindBody(&body); err != nil || body.Name == "" || len(body.Name) > 64 {
		return e.BadRequestError("Name the key.", nil)
	}
	col, err := p.app.FindCollectionByNameOrId("storage_keys")
	if err != nil {
		return err
	}
	access := "ac" + randomKey(9)
	secret := randomKey(20)
	rec := core.NewRecord(col)
	rec.Set("namespace", ns.Id)
	rec.Set("name", body.Name)
	rec.Set("access_key_id", access)
	rec.Set("secret", secret)
	rec.Set("created_by", e.Auth.Id)
	if err := p.app.Save(rec); err != nil {
		return err
	}
	p.storageKeys.put(cachedStorageKey{id: access, namespace: ns.Id, secret: secret})
	return e.JSON(200, map[string]any{
		"id": rec.Id, "name": body.Name, "access_key_id": access, "secret": secret, "created": rec.GetDateTime("created"),
	})
}

func (p *Platform) listStorageKeys(e *core.RequestEvent) error {
	ns, err := p.namespaceAdmin(e)
	if err != nil {
		return err
	}
	rows, err := p.app.FindRecordsByFilter("storage_keys", "namespace = {:n}", "created", 0, 0, map[string]any{"n": ns.Id})
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, map[string]any{
			"id": row.Id, "name": row.GetString("name"), "access_key_id": row.GetString("access_key_id"),
			"created": row.GetDateTime("created"), "created_by": row.GetString("created_by"),
		})
	}
	return e.JSON(200, out)
}

func (p *Platform) deleteStorageKey(e *core.RequestEvent) error {
	ns, err := p.namespaceAdmin(e)
	if err != nil {
		return err
	}
	row, err := p.app.FindRecordById("storage_keys", e.Request.PathValue("key"))
	if err != nil || row.GetString("namespace") != ns.Id {
		return apis.NewNotFoundError("Key not found.", nil)
	}
	access := row.GetString("access_key_id")
	if err := p.app.Delete(row); err != nil {
		return err
	}
	p.storageKeys.forget(access)
	return e.NoContent(204)
}

func (p *Platform) storageSecret(accessKeyID string) (cachedStorageKey, bool) {
	if k, ok := p.storageKeys.get(accessKeyID); ok {
		return k, true
	}
	row, err := p.app.FindFirstRecordByData("storage_keys", "access_key_id", accessKeyID)
	if err != nil {
		return cachedStorageKey{}, false
	}
	k := cachedStorageKey{id: accessKeyID, namespace: row.GetString("namespace"), secret: row.GetString("secret")}
	p.storageKeys.put(k)
	return k, true
}

func randomKey(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}
