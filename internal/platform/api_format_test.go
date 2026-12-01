package platform

import (
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func formatCall(t *testing.T, app *tests.TestApp, method, path, body string, headers map[string]string, status int, contentType string, want ...string) {
	t.Helper()
	(&tests.ApiScenario{
		Name: method + " " + path + " " + headers["Accept"] + headers["Content-Type"], Method: method, URL: path,
		Body: strings.NewReader(body), Headers: headers, ExpectedStatus: status, ExpectedContent: want,
		TestAppFactory: func(testing.TB) *tests.TestApp { return app }, DisableTestAppCleanup: true,
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			if !strings.HasPrefix(res.Header.Get("Content-Type"), contentType) {
				t.Fatalf("Content-Type %q, want %q", res.Header.Get("Content-Type"), contentType)
			}
			if !strings.Contains(res.Header.Get("Vary"), "Accept") {
				t.Fatal("expected Vary: Accept")
			}
		},
	}).Test(t)
}

func TestAPIFormats(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	namespace := svc.GetString("namespace")
	key := issueKey(t, app, userToken(t, app, "erin"), namespace, levelWrite).Token
	auth := func(extra map[string]string) map[string]string {
		h := map[string]string{"Authorization": key}
		for k, v := range extra {
			h[k] = v
		}
		return h
	}
	service := "/api/collections/services/records/" + svc.Id

	// Responses follow Accept; JSON stays the default.
	formatCall(t, app, "GET", service, "", auth(nil), 200, "application/json", `"name":"hello"`)
	formatCall(t, app, "GET", service, "", auth(map[string]string{"Accept": "application/yaml"}), 200, "application/yaml", "name: hello\n", "collectionName: services\n")
	formatCall(t, app, "GET", "/api/collections/services/records", "", auth(map[string]string{"Accept": "text/toon"}), 200, "text/toon", "items[1]", "name: hello")
	// Errors are translated too, including ones raised before the handler.
	formatCall(t, app, "GET", service, "", map[string]string{"Authorization": "ac_key_bad.key", "Accept": "application/yaml"}, 401, "application/yaml", "status: 401\n")
	formatCall(t, app, "GET", "/api/collections/services/records/missing0000000", "", auth(map[string]string{"Accept": "text/toon"}), 404, "text/toon", "status: 404")
	// Non-JSON responses pass through.
	formatCall(t, app, "GET", "/api/health", "", map[string]string{"Accept": "text/toon"}, 200, "text/toon", "message: API is healthy.")

	// Request bodies may be YAML or TOON.
	formatCall(t, app, "PATCH", service, "cell_count: 2\n", auth(map[string]string{"Content-Type": "application/yaml"}), 200, "application/json", `"cell_count":2`)
	formatCall(t, app, "PATCH", service, "cell_count: 3\nstay_current: true\n", auth(map[string]string{"Content-Type": "text/toon", "Accept": "application/yaml"}), 200, "application/yaml", "cell_count: 3\n", "stay_current: true\n")
	formatCall(t, app, "PATCH", service, "cell_count: [", auth(map[string]string{"Content-Type": "application/yaml"}), 400, "application/json", "not valid YAML")
	// Field allowlists still apply to translated bodies.
	formatCall(t, app, "PATCH", service, "git_generation: 9\n", auth(map[string]string{"Content-Type": "application/yaml"}), 400, "application/json", "git_generation")
	stored, err := app.FindRecordById("services", svc.Id)
	if err != nil || stored.GetInt("cell_count") != 3 || !stored.GetBool("stay_current") {
		t.Fatalf("translated updates were not saved: %v", err)
	}
}
