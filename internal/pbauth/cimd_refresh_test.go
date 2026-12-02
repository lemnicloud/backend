package pbauth

import (
	"context"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	_ "angelcloud/backend/internal/migrations"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// A CIMD client's callbacks are read again when a request names one the stored record lacks,
// at most once a minute, and superusers' settings survive the refresh.
func TestCIMDClientRefresh(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	const id = "https://client.example/oauth/metadata.json"
	callbacks := []string{"https://client.example/callback"}
	fetches := 0
	p := Register(app, Config{Scopes: []string{"namespaces:read", "namespaces:write"},
		CIMDHosts: func(core.App) []string { return []string{"client.example"} }})
	p.fetch = func(context.Context, *url.URL) (clientDocument, error) {
		fetches++
		return clientDocument{ID: id, Name: "Example agent", Callbacks: slices.Clone(callbacks), AuthMethod: "none"}, nil
	}
	authorize := func(callback string) (*core.Record, error) {
		e := &core.RequestEvent{App: app}
		e.Request = httptest.NewRequest("GET", "/oauth/authorize", nil)
		return p.authorizeClient(e, id, callback)
	}

	client, err := authorize(callbacks[0])
	if err != nil || client.GetString("source") != "cimd" || fetches != 1 {
		t.Fatalf("first authorization: %v, %d fetches", err, fetches)
	}
	// A superuser narrows the client. A refresh must not widen it again.
	client, err = app.FindRecordById(clientCollection, client.Id)
	if err != nil {
		t.Fatal(err)
	}
	client.Set("scopes", []string{"namespaces:read"})
	if err := app.Save(client); err != nil {
		t.Fatal(err)
	}

	// A known callback doesn't fetch the document.
	if _, err := authorize(callbacks[0]); err != nil || fetches != 1 {
		t.Fatalf("known callback: %v, %d fetches", err, fetches)
	}
	// The client adds a callback, and the next request with it refreshes the record.
	callbacks = append(callbacks, "https://client.example/new-callback")
	client, err = authorize(callbacks[1])
	if err != nil || fetches != 2 || !matchingCallback(client, callbacks[1]) {
		t.Fatalf("new callback: %v, %d fetches", err, fetches)
	}
	stored, err := app.FindRecordById(clientCollection, client.Id)
	if err != nil || !strings.Contains(stored.GetString("redirect_uris"), callbacks[1]) ||
		!slices.Equal(stored.GetStringSlice("scopes"), []string{"namespaces:read"}) {
		t.Fatalf("refresh did not keep superuser settings: %v %v", err, stored.GetStringSlice("scopes"))
	}
	// An unknown callback refreshes at most once a minute, and stays refused.
	client, err = authorize("https://client.example/unknown")
	if err != nil || fetches != 2 || matchingCallback(client, "https://client.example/unknown") {
		t.Fatalf("throttled refresh: %v, %d fetches", err, fetches)
	}
	p.refreshed.Clear()
	client, err = authorize("https://client.example/unknown")
	if err != nil || fetches != 3 || matchingCallback(client, "https://client.example/unknown") {
		t.Fatalf("unlisted callback: %v, %d fetches", err, fetches)
	}
	// A disabled client is refused, and isn't recreated from its document.
	stored.Set("disabled", true)
	if err := app.Save(stored); err != nil {
		t.Fatal(err)
	}
	if _, err := authorize(callbacks[0]); err != invalidClient || fetches != 3 {
		t.Fatalf("disabled client: %v, %d fetches", err, fetches)
	}
}

// A CIMD document's loopback callbacks match on any port, localhost included, because a CLI
// such as Claude Code registers http://localhost/callback and listens on a free port.
func TestCIMDLoopbackCallback(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	const id = "https://claude.example/oauth/claude-code-client-metadata"
	p := Register(app, Config{Scopes: []string{"namespaces:read"},
		CIMDHosts: func(core.App) []string { return []string{"claude.example"} }})
	p.fetch = func(context.Context, *url.URL) (clientDocument, error) {
		return clientDocument{ID: id, Name: "Claude Code", AuthMethod: "none",
			Callbacks: []string{"http://localhost/callback", "http://127.0.0.1/callback"}}, nil
	}
	authorize := func(callback string) (*core.Record, error) {
		e := &core.RequestEvent{App: app}
		e.Request = httptest.NewRequest("GET", "/oauth/authorize", nil)
		return p.authorizeClient(e, id, callback)
	}
	client, err := authorize("http://localhost:49168/callback")
	if err != nil {
		t.Fatalf("first authorization: %v", err)
	}
	for callback, want := range map[string]bool{
		"http://localhost:49168/callback": true,
		"http://localhost:1234/callback":  true,
		"http://127.0.0.1:5555/callback":  true,
		"http://localhost:49168/other":    false,
		"http://127.0.0.2:5555/callback":  false,
		"https://localhost:443/callback":  false,
	} {
		if got := matchingCallback(client, callback); got != want {
			t.Errorf("matchingCallback(%q) = %v, want %v", callback, got, want)
		}
	}
	// A path the document doesn't list stays refused, on any port.
	p.refreshed.Clear()
	if client, err := authorize("http://localhost:9/elsewhere"); err != nil || matchingCallback(client, "http://localhost:9/elsewhere") {
		t.Fatalf("unlisted loopback path: %v", err)
	}
}
