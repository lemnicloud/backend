package pbauth

import (
	"testing"
	"time"

	_ "angelcloud/backend/internal/migrations"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A registered client with no active connection is deleted once it's a week old. One with an
// active connection, or that isn't registered, stays.
func TestCleanupRegisteredClients(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	Register(app, Config{Scopes: []string{"namespaces:read"}})
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		t.Fatal(err)
	}
	user := core.NewRecord(users)
	user.SetEmail("dcr@example.test")
	user.SetPassword("password-1234567")
	user.Set("handle", "dcr-user")
	user.Set("name", "DCR user")
	if err := app.Save(user); err != nil {
		t.Fatal(err)
	}
	client := func(id, source string, age time.Duration, connection string) *core.Record {
		t.Helper()
		record, err := newRecord(app, clientCollection)
		if err != nil {
			t.Fatal(err)
		}
		record.Set("client_id", id)
		record.Set("name", id)
		record.Set("preset", "mcp")
		record.Set("source", source)
		record.Set("redirect_uris", "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-"+id)
		record.Set("scopes", []string{"namespaces:read"})
		record.Set("resources", []string{"mcp"})
		if err := app.Save(record); err != nil {
			t.Fatal(err)
		}
		created := time.Now().UTC().Add(-age).Format(types.DefaultDateLayout)
		if _, err := app.DB().NewQuery("UPDATE oauth_clients SET created = {:created} WHERE id = {:id}").
			Bind(dbx.Params{"created": created, "id": record.Id}).Execute(); err != nil {
			t.Fatal(err)
		}
		if connection != "" {
			c, err := newRecord(app, connectionCollection)
			if err != nil {
				t.Fatal(err)
			}
			c.Set("user", user.Id)
			c.Set("client", record.Id)
			c.Set("scopes", []string{"namespaces:read"})
			c.Set("resources", []string{"mcp"})
			c.Set("revoked", connection == "revoked")
			if err := app.Save(c); err != nil {
				t.Fatal(err)
			}
		}
		return record
	}
	week := 7 * 24 * time.Hour
	unused := client("unused", "dcr", week+time.Hour, "")
	revoked := client("revoked", "dcr", week+time.Hour, "revoked")
	connected := client("connected", "dcr", week+time.Hour, "active")
	recent := client("recent", "dcr", time.Hour, "")
	admin := client("admin", "admin", week+time.Hour, "")

	if err := cleanupOAuth(app); err != nil {
		t.Fatal(err)
	}
	for record, kept := range map[*core.Record]bool{unused: false, revoked: false, connected: true, recent: true, admin: true} {
		_, err := app.FindRecordById(clientCollection, record.Id)
		if (err == nil) != kept {
			t.Errorf("client %s: kept %v, want %v", record.GetString("client_id"), err == nil, kept)
		}
	}
}

func TestDCRPrefixes(t *testing.T) {
	for prefix, valid := range map[string]bool{
		"https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-": true,
		"https://oauth-redirect.googleusercontent.com/":                          false,
		"https://oauth-redirect.googleusercontent.com":                           false,
		"http://oauth-redirect.googleusercontent.com/r/":                         false,
		"https://oauth-redirect.googleusercontent.com/r/?x=":                     false,
		"https://oauth-redirect.googleusercontent.com/r/%2e":                     false,
		"https://oauth-redirect.googleusercontent.com/r/./x":                     false,
		"https://user@oauth-redirect.googleusercontent.com/r/":                   false,
	} {
		if validDCRPrefix(prefix) != valid {
			t.Errorf("validDCRPrefix(%q) = %v, want %v", prefix, !valid, valid)
		}
	}
}
