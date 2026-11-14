package platform

import (
	"encoding/json"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestNormalizeRoutePath(t *testing.T) {
	for raw, want := range map[string]string{"/api": "/api", "api": "/api", "/api/": "/api", " /api/v1/ ": "/api/v1", "/a.b_c-d~e": "/a.b_c-d~e",
		"/.well-known/apple-developer-merchantid-domain-association": "/.well-known/apple-developer-merchantid-domain-association",
		"/.well-known/angelcloudish":                                 "/.well-known/angelcloudish", "/.well-known/acme-challenges": "/.well-known/acme-challenges"} {
		if got, err := normalizeRoutePath(raw, false); err != nil || got != want {
			t.Errorf("%q = %q, %v", raw, got, err)
		}
	}
	// An exact route covers nothing under its path, so it can be /.well-known, but not a
	// reserved path or one inside it.
	if got, err := normalizeRoutePath("/.well-known/", true); err != nil || got != "/.well-known" {
		t.Errorf("exact /.well-known = %q, %v", got, err)
	}
	for _, raw := range []string{"/.well-known/angelcloud", "/.well-known/acme-challenge/x", "/"} {
		if got, err := normalizeRoutePath(raw, true); err == nil {
			t.Errorf("exact %q accepted as %q", raw, got)
		}
	}
	for _, raw := range []string{"", "/", "//", "/a b", "/api/*", "/a/../b", "/.", "/a//b", "/.well-known", "/.well-known/angelcloud", "/.well-known/angelcloud/domain", "/.WELL-KNOWN/ACME-CHALLENGE/x", "/.well-known/acme-challenge", "/a?b", "/" + strings.Repeat("a", 128)} {
		if got, err := normalizeRoutePath(raw, false); err == nil {
			t.Errorf("%q accepted as %q", raw, got)
		}
	}
}

func routeTarget(t testing.TB, app core.App, svc *core.Record, name, kind string, port int) *core.Record {
	t.Helper()
	return mustCreate(t, app, "services", map[string]any{"namespace": svc.GetString("namespace"), "name": name, "type": kind, "port": port,
		"repo_url": "https://git.example.com/" + name + ".git", "runtime": svc.GetString("runtime"), "entrypoint": "./x", "tier": svc.GetString("tier"), "cell_count": 0})
}

func TestServiceRouteAPI(t *testing.T) {
	app, svc, _ := domainFixture(t)
	api := routeTarget(t, app, svc, "backend", "web", 8081)
	worker := routeTarget(t, app, svc, "jobs", "worker", 0)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	admin, err := app.FindRecordById("users", ns.GetStringSlice("admins")[0])
	if err != nil {
		t.Fatal(err)
	}
	admin.SetVerified(true)
	if err := app.Save(admin); err != nil {
		t.Fatal(err)
	}
	token, _ := admin.NewAuthToken()
	stranger, _ := newUser(t, app, "stranger")
	strangerToken, _ := stranger.NewAuthToken()
	otherSvc := mustCreate(t, app, "services", map[string]any{"namespace": mustFirst(t, app, "namespaces", "personal_for", stranger.Id).Id, "name": "theirs", "type": "web", "port": 80,
		"repo_url": "https://git.example.com/t.git", "runtime": svc.GetString("runtime"), "entrypoint": "./x", "tier": svc.GetString("tier"), "cell_count": 0})
	factory := func(testing.TB) *tests.TestApp { return app }
	url := "/api/services/" + svc.Id + "/routes"
	post := func(name, tok, body string, status int, want ...string) {
		t.Helper()
		(&tests.ApiScenario{
			Name: name, Method: http.MethodPost, URL: url, Body: strings.NewReader(body),
			Headers:         map[string]string{"Authorization": tok, "Content-Type": "application/json"},
			ExpectedStatus:  status,
			ExpectedContent: want,
			TestAppFactory:  factory, DisableTestAppCleanup: true,
		}).Test(t)
	}
	post("a route", token, `{"path": "api/", "target": "`+api.Id+`"}`, 200, `"path":"/api"`)
	post("a route that strips its path", token, `{"path": "/strip", "target": "`+api.Id+`", "strip_path": true}`, 200, `"strip_path":true`)
	post("the same path in another case", token, `{"path": "/API", "target": "`+api.Id+`"}`, 400, "already has a route")
	post("an exact route for the same path", token, `{"path": "/api", "target": "`+api.Id+`", "exact": true}`, 200, `"exact":true`)
	post("a second exact route", token, `{"path": "/Api", "target": "`+api.Id+`", "exact": true}`, 400, "already has an exact route")
	post("own primary", token, `{"path": "/self", "target": "`+svc.Id+`"}`, 200, `"target_port":0`)
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9090, Label: "metrics"}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	post("own additional", token, `{"path":"/metrics","target":"`+svc.Id+`","target_port":2}`, 200, `"target_port":2`)
	post("missing slot", token, `{"path":"/missing","target":"`+svc.Id+`","target_port":1}`, 400, "configured destination port")
	api, _ = app.FindRecordById("services", api.Id)
	api.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9090}})
	if err := app.Save(api); err != nil {
		t.Fatal(err)
	}
	post("other additional", token, `{"path":"/other","target":"`+api.Id+`","target_port":2}`, 400, "primary port")
	post("invalid slot", token, `{"path":"/invalid","target":"`+svc.Id+`","target_port":10}`, 400, "primary port")
	post("a worker", token, `{"path": "/w", "target": "`+worker.Id+`"}`, 400, "Choose a web service")
	post("another namespace's service", token, `{"path": "/x", "target": "`+otherSvc.Id+`"}`, 400, "in this namespace")
	post("a reserved path", token, `{"path": "/.well-known/angelcloud/domain", "target": "`+api.Id+`"}`, 400, "reserved")
	post("the rest of /.well-known", token, `{"path": "/.well-known/apple-app-site-association", "target": "`+api.Id+`"}`, 200, `"path":"/.well-known/apple-app-site-association"`)
	post("someone outside the namespace", strangerToken, `{"path": "/y", "target": "`+api.Id+`"}`, 404, "Service not found")
	row, err := app.FindFirstRecordByFilter("service_routes", "path = '/api' && exact = false")
	if err != nil {
		t.Fatal(err)
	}
	(&tests.ApiScenario{
		Name: "records can't be written directly", Method: http.MethodPost, URL: "/api/collections/service_routes/records",
		Body:            strings.NewReader(`{"service": "` + svc.Id + `", "namespace": "` + ns.Id + `", "path": "/z", "target": "` + otherSvc.Id + `"}`),
		Headers:         map[string]string{"Authorization": token, "Content-Type": "application/json"},
		ExpectedStatus:  403,
		ExpectedContent: []string{`"status":403`},
		TestAppFactory:  factory, DisableTestAppCleanup: true,
	}).Test(t)
	(&tests.ApiScenario{
		Name: "delete", Method: http.MethodDelete, URL: url + "/" + row.Id, Headers: map[string]string{"Authorization": token},
		ExpectedStatus: 204, TestAppFactory: factory, DisableTestAppCleanup: true,
	}).Test(t)
	if _, err := app.FindRecordById("service_routes", row.Id); err == nil {
		t.Fatal("not deleted")
	}
}

func mustFirst(t testing.TB, app core.App, collection, field, value string) *core.Record {
	t.Helper()
	r, err := app.FindFirstRecordByData(collection, field, value)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type renderedRoute struct {
	ID    string `json:"@id"`
	Match []struct {
		Host []string `json:"host"`
		Path []string `json:"path"`
	} `json:"match"`
	Handle []map[string]any `json:"handle"`
}

func renderedHTTPRoutes(t *testing.T, app core.App) (map[string]renderedRoute, []string, map[string]any) {
	t.Helper()
	edge, err := app.FindFirstRecordByData("edges", "name", "edge")
	if err != nil {
		edge = mustCreate(t, app, "edges", map[string]any{"name": "edge", "admin_url": "http://127.0.0.1:2019"})
	}
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			HTTP struct {
				Servers map[string]struct {
					Routes []renderedRoute `json:"routes"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	var whole map[string]any
	_ = json.Unmarshal(raw, &whole)
	byID := map[string]renderedRoute{}
	var order []string
	for _, r := range cfg.Apps.HTTP.Servers["http"].Routes {
		byID[r.ID] = r
		order = append(order, r.ID)
	}
	return byID, order, whole
}

func TestServiceRoutesInCaddyConfig(t *testing.T) {
	app, svc, d := domainFixture(t)
	api := routeTarget(t, app, svc, "backend", "web", 8081)
	if err := saveDomainDNS(app, d.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	runner := firstRecordID(t, app, "runners")
	rel := mustCreate(t, app, "releases", map[string]any{"service": api.Id, "namespace": api.GetString("namespace"), "version": 1, "status": "ready", "runner": runner, "commit_sha": "abc123", "port": 8081})
	apiCell := mustCreate(t, app, "cells", map[string]any{"service": api.Id, "namespace": api.GetString("namespace"), "slot": 0, "desired_state": "running", "runner": runner, "release": rel.Id, "tier": api.GetString("tier")})
	setCellState(t, app, apiCell, "running", "127.0.0.1")
	route := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/api", "target": api.Id})
	longer := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/api/v2", "target": api.Id, "strip_path": true})

	routes, order, whole := renderedHTTPRoutes(t, app)
	redirect, ok := routes["http-path-route-redirect-"+route.Id]
	if !ok {
		t.Fatalf("no redirect in %v", order)
	}
	if got := redirect.Match[0].Path; len(got) != 1 || got[0] != "/api" {
		t.Fatalf("redirect path = %v", got)
	}
	if got := redirect.Match[0].Host; !slices.Contains(got, "app.customer.com") || !slices.Contains(got, domainTarget(app, svc)) {
		t.Fatalf("a route should apply on the service's address and custom domains: %v", got)
	}
	proxy := routes["http-path-route-"+route.Id]
	if got := proxy.Match[0].Path; len(got) != 1 || got[0] != "/api/*" {
		t.Fatalf("proxy path = %v", got)
	}
	last := proxy.Handle[len(proxy.Handle)-1]
	if last["handler"] != "reverse_proxy" || !strings.Contains(mustJSON(last["upstreams"]), "127.0.0.1:8081") {
		t.Fatalf("proxy = %v", last)
	}
	if !strings.Contains(mustJSON(proxy.Handle), api.Id) {
		t.Fatal("access logs don't name the target service")
	}
	if strings.Contains(mustJSON(proxy.Handle), "strip_path_prefix") {
		t.Fatal("a route stripped its path without being asked")
	}
	stripped := routes["http-path-route-"+longer.Id].Handle
	if h := stripped[len(stripped)-2]; h["handler"] != "rewrite" || h["strip_path_prefix"] != "/api/v2" {
		t.Fatalf("handler before the proxy = %v", h)
	}
	at := func(id string) int { return indexOf(order, id) }
	if at("http-path-route-"+longer.Id) > at("http-path-route-"+route.Id) {
		t.Fatal("a longer path must come first")
	}
	if at("http-path-route-"+route.Id) > at("http-svc-"+svc.Id) {
		t.Fatal("routes must come before the service")
	}

	// An exact route answers its path alone: no redirect, nothing under it, and ahead of the
	// other route for the same path, whose redirect would otherwise answer first.
	exact := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/api", "target": api.Id, "exact": true})
	exactStripped := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/health", "target": api.Id, "exact": true, "strip_path": true})
	routes, order, whole = renderedHTTPRoutes(t, app)
	if _, ok := routes["http-path-route-redirect-"+exact.Id]; ok {
		t.Fatal("an exact route redirects")
	}
	if got := routes["http-path-route-"+exact.Id].Match[0].Path; len(got) != 1 || got[0] != "/api" {
		t.Fatalf("exact path = %v", got)
	}
	if h := routes["http-path-route-"+exact.Id].Handle; strings.Contains(mustJSON(h), `"rewrite"`) {
		t.Fatalf("an exact route rewrote its path without being asked: %v", h)
	}
	if at("http-path-route-"+exact.Id) > at("http-path-route-redirect-"+route.Id) {
		t.Fatal("an exact route must come before the redirect for its path")
	}
	es := routes["http-path-route-"+exactStripped.Id].Handle
	if h := es[len(es)-2]; h["handler"] != "rewrite" || h["uri"] != "/" {
		t.Fatalf("stripped exact route rewrites with %v", h)
	}
	if out := os.Getenv("SERVICE_ROUTES_DUMP"); out != "" {
		b, _ := json.Marshal(whole)
		_ = os.WriteFile(out, b, 0o600)
	}

	// With no custom domain at all, a route still works on the service's own address.
	noDomains := routeTarget(t, app, svc, "plain", "web", 8082)
	onDefault := mustCreate(t, app, "service_routes", map[string]any{"service": noDomains.Id, "namespace": svc.GetString("namespace"), "path": "/api", "target": api.Id})
	routes, _, _ = renderedHTTPRoutes(t, app)
	if got := routes["http-path-route-"+onDefault.Id].Match; len(got) != 1 || len(got[0].Host) != 1 || got[0].Host[0] != domainTarget(app, noDomains) {
		t.Fatalf("route on the default address = %+v", got)
	}

	// The target stopped: a 503 (the unavailable page, from the error routes), not a request to nowhere.
	setCellState(t, app, apiCell, "stopped", "")
	routes, _, _ = renderedHTTPRoutes(t, app)
	h := routes["http-path-route-"+route.Id].Handle
	if last := h[len(h)-1]; last["handler"] != "error" || last["status_code"] != float64(503) {
		t.Fatalf("stopped target = %v", last)
	}

	// A route from another namespace is never rendered, even if a row somehow exists.
	stranger, _ := newUser(t, app, "stranger")
	other := mustCreate(t, app, "services", map[string]any{"namespace": mustFirst(t, app, "namespaces", "personal_for", stranger.Id).Id, "name": "theirs", "type": "web", "port": 80,
		"repo_url": "https://git.example.com/t.git", "runtime": svc.GetString("runtime"), "entrypoint": "./x", "tier": svc.GetString("tier"), "cell_count": 0})
	bad := mustCreate(t, app, "service_routes", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "path": "/steal", "target": other.Id})
	routes, _, _ = renderedHTTPRoutes(t, app)
	if _, ok := routes["http-path-route-"+bad.Id]; ok {
		t.Fatal("rendered a route into another namespace")
	}

	// Deleting the target removes its routes.
	if err := app.Delete(api); err != nil {
		t.Fatal(err)
	}
	if _, err := app.FindRecordById("service_routes", route.Id); err == nil {
		t.Fatal("the route outlived its target")
	}
}

func firstRecordID(t testing.TB, app core.App, collection string) string {
	t.Helper()
	rows, err := app.FindAllRecords(collection)
	if err != nil || len(rows) == 0 {
		t.Fatalf("%s: %d, %v", collection, len(rows), err)
	}
	return rows[0].Id
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func indexOf(list []string, want string) int {
	for i, s := range list {
		if s == want {
			return i
		}
	}
	return -1
}
