package platform

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type renderedEdgeServer struct {
	Routes []struct {
		ID     string           `json:"@id"`
		Handle []map[string]any `json:"handle"`
	} `json:"routes"`
	Errors *struct {
		Routes []struct {
			ID       string              `json:"@id"`
			Match    []map[string]string `json:"match"`
			Handle   []map[string]any    `json:"handle"`
			Terminal bool                `json:"terminal"`
		} `json:"routes"`
	} `json:"errors"`
}

// edgePagesFixture renders a config with an idle web service, served on both :80 and :443.
func edgePagesFixture(t *testing.T, app core.App, svc *core.Record) map[string]renderedEdgeServer {
	t.Helper()
	setConfig(t, app, "services.domain", "apps.example")
	setConfig(t, app, "edge.tls_ask_url", "http://127.0.0.1:3000/internal/tls/ask")
	edge, err := app.FindFirstRecordByData("edges", "name", "edge1")
	if err != nil {
		edge = mustCreate(t, app, "edges", map[string]any{"name": "edge1", "admin_url": "http://127.0.0.1:2019"})
	}
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Apps struct {
			HTTP struct {
				Servers map[string]renderedEdgeServer `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Apps.HTTP.Servers) != 2 {
		t.Fatalf("servers = %v", doc.Apps.HTTP.Servers)
	}
	return doc.Apps.HTTP.Servers
}

func lastHandler(t *testing.T, server renderedEdgeServer, id string) map[string]any {
	t.Helper()
	for _, r := range server.Routes {
		if r.ID == id {
			return r.Handle[len(r.Handle)-1]
		}
	}
	t.Fatalf("route %s not found", id)
	return nil
}

func catchAll(server renderedEdgeServer) []map[string]any {
	return server.Routes[len(server.Routes)-1].Handle
}

func TestEdgePagesServed(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 0)
	notFoundPage := configString(app, edgePageNotFoundKey)
	unavailablePage := configString(app, edgePageUnavailableKey)
	if !strings.HasPrefix(notFoundPage, "<!doctype html>") || !strings.HasPrefix(unavailablePage, "<!doctype html>") {
		t.Fatal("the migration did not seed both pages")
	}
	for name, server := range edgePagesFixture(t, app, svc) {
		prefix := name + "-"
		// Unknown hostname: the page, as HTML, still logged to no account.
		handle := catchAll(server)
		if len(handle) != 2 || handle[0]["key"] != "logs_account_id" || handle[0]["value"] != "0" {
			t.Fatalf("%s catch-all = %v", name, handle)
		}
		page := handle[1]
		headers, _ := page["headers"].(map[string]any)
		if page["handler"] != "static_response" || page["status_code"] != float64(404) || page["body"] != notFoundPage ||
			!jsonListIs(headers["Content-Type"], "text/html; charset=utf-8") || !jsonListIs(headers["Cache-Control"], "no-store") {
			t.Fatalf("%s 404 = %v", name, page)
		}
		// A service with no running cell errors, and the error routes answer.
		if last := lastHandler(t, server, prefix+"svc-"+svc.Id); last["handler"] != "error" || last["status_code"] != float64(503) {
			t.Fatalf("%s idle service = %v", name, last)
		}
		if server.Errors == nil || len(server.Errors.Routes) != 1 {
			t.Fatalf("%s errors = %+v", name, server.Errors)
		}
		route := server.Errors.Routes[0]
		if route.ID != prefix+"unavailable" || !route.Terminal || len(route.Match) != 1 ||
			route.Match[0]["expression"] != "{http.error.status_code} in [502, 503, 504]" || len(route.Handle) != 1 {
			t.Fatalf("%s error route = %+v", name, route)
		}
		h := route.Handle[0]
		headers, _ = h["headers"].(map[string]any)
		if h["handler"] != "static_response" || h["status_code"] != "{http.error.status_code}" || h["body"] != unavailablePage ||
			!jsonListIs(headers["Content-Type"], "text/html; charset=utf-8") || !jsonListIs(headers["Cache-Control"], "no-store") {
			t.Fatalf("%s error response = %v", name, h)
		}
	}
}

func TestEdgePagesEmptyKeepPlainText(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 0)
	setConfig(t, app, edgePageNotFoundKey, "")
	setConfig(t, app, edgePageUnavailableKey, "")
	for name, server := range edgePagesFixture(t, app, svc) {
		if server.Errors != nil {
			t.Errorf("%s has error routes without a page: %+v", name, server.Errors)
		}
		want := map[string]any{"handler": "static_response", "status_code": float64(404), "body": "no such service\n"}
		if got := catchAll(server)[1]; !sameJSON(got, want) {
			t.Errorf("%s 404 = %v", name, got)
		}
		want = map[string]any{"handler": "static_response", "status_code": float64(503), "body": "service not running\n"}
		if got := lastHandler(t, server, name+"-svc-"+svc.Id); !sameJSON(got, want) {
			t.Errorf("%s idle service = %v", name, got)
		}
	}
}

func TestEdgePagesTriggerRerender(t *testing.T) {
	app := newApp(t)
	for _, key := range []string{edgePageNotFoundKey, edgePageUnavailableKey} {
		r, err := app.FindFirstRecordByData("platform_config", "key", key)
		if err != nil {
			t.Fatal(err)
		}
		if !edgePlatformConfigRecord(r) {
			t.Errorf("a change to %s does not re-render the edges", key)
		}
	}
}

func jsonListIs(v any, want string) bool {
	l, ok := v.([]any)
	return ok && len(l) == 1 && l[0] == want
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
