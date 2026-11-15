package platform

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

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

// An exact route answers its path alone: no redirect, nothing under it, and ahead of the
// other route for the same path, whose redirect would otherwise answer first.

// With no custom domain at all, a route still works on the service's own address.

// The target stopped: a 503 (the unavailable page, from the error routes), not a request to nowhere.

// A route from another namespace is never rendered, even if a row somehow exists.

// Deleting the target removes its routes.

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
