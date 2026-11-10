package platform

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/platformkey"
)

// storeEnv saves one encrypted variable directly.
func storeEnv(t testing.TB, app core.App, svc *core.Record, key, value string, secret bool) {
	t.Helper()
	aead, err := envCipher(app, svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := platformkey.SealEnv(aead, svc.GetString("namespace"), svc.Id, key, value)
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "env_vars", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "key": key, "ciphertext": sealed, "secret": secret})
}

// storedEnv decrypts one stored variable.
func storedEnv(t testing.TB, app core.App, serviceID, key string) string {
	t.Helper()
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		t.Fatal(err)
	}
	_, values, err := envValues(app, svc)
	if err != nil {
		t.Fatal(err)
	}
	return values[key]
}

func TestNamespaceKeyIsSetAndKept(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	wrapped := ns.GetString("encryption_key")
	if wrapped == "" {
		t.Fatal("a new namespace has no key")
	}
	if _, err := platformkey.ZFSKey(app.DataDir(), ns.Id, wrapped); err != nil {
		t.Fatalf("the key doesn't unwrap under the namespace's id: %v", err)
	}
	ns.Set("encryption_key", "")
	ns.Set("display_name", "Renamed")
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if ns.GetString("encryption_key") != wrapped || ns.GetString("display_name") != "Renamed" {
		t.Fatal("saving a namespace changed its key")
	}
}

func TestFillNamespaceKeys(t *testing.T) {
	app, svc, _ := domainFixture(t)
	if err := checkPlatformKey(app); err != nil {
		t.Fatal(err)
	}
	ns := svc.GetString("namespace")
	s := snapshotForKeys(ns, "deleted")
	if err := fillNamespaceKeys(app, s); err != nil {
		t.Fatal(err)
	}
	if len(s.NamespaceKeys) != 0 {
		t.Fatalf("a deleted volume alone sent %d keys", len(s.NamespaceKeys))
	}
	s = snapshotForKeys(ns, "running")
	if err := fillNamespaceKeys(app, s); err != nil {
		t.Fatal(err)
	}
	if len(s.NamespaceKeys) != 1 || s.NamespaceKeys[0].NamespaceID != ns || len(s.NamespaceKeys[0].ZFSKey) != 32 {
		t.Fatalf("keys = %d", len(s.NamespaceKeys))
	}
	want, err := NamespaceZFSKey(app, ns)
	if err != nil || !slices.Equal(want, s.NamespaceKeys[0].ZFSKey) {
		t.Fatalf("snapshot key differs from the operator command's, %v", err)
	}
}

func TestGetEnv(t *testing.T) {
	app, svc, _ := domainFixture(t)
	storeEnv(t, app, svc, "PLAIN", "plain value", false)
	storeEnv(t, app, svc, "TOKEN", "s3cret", true)
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	readers := ns.GetStringSlice("readers")
	if len(readers) == 0 {
		t.Fatal("fixture namespace has no readers")
	}
	reader, err := app.FindRecordById("users", readers[0])
	if err != nil {
		t.Fatal(err)
	}
	token, err := reader.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	outsider := mustCreate(t, app, "users", map[string]any{"email": "outsider@example.com", "password": "password123", "name": "Outsider", "handle": "outsider"})
	outsiderToken, err := outsider.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	factory := func(tb testing.TB) *tests.TestApp { return app }
	url := "/api/services/" + svc.Id + "/env"
	(&tests.ApiScenario{
		Name: "a reader sees plain values but not secrets", Method: http.MethodGet, URL: url,
		Headers:            map[string]string{"Authorization": token},
		ExpectedStatus:     200,
		ExpectedContent:    []string{`"key":"PLAIN"`, `"value":"plain value"`, `"key":"TOKEN"`, `"value":""`, `"secret":true`},
		NotExpectedContent: []string{"s3cret"},
		TestAppFactory:     factory, DisableTestAppCleanup: true,
	}).Test(t)
	(&tests.ApiScenario{
		Name: "someone outside the namespace", Method: http.MethodGet, URL: url,
		Headers:         map[string]string{"Authorization": outsiderToken},
		ExpectedStatus:  404,
		ExpectedContent: []string{"Service not found"},
		TestAppFactory:  factory, DisableTestAppCleanup: true,
	}).Test(t)
	(&tests.ApiScenario{
		Name: "records API no longer lists variables", Method: http.MethodGet, URL: "/api/collections/env_vars/records",
		Headers:         map[string]string{"Authorization": token},
		ExpectedStatus:  403,
		ExpectedContent: []string{`"status":403`},
		TestAppFactory:  factory, DisableTestAppCleanup: true,
	}).Test(t)
	rows, err := app.FindAllRecords("env_vars")
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if strings.Contains(r.GetString("ciphertext"), "value") || !strings.HasPrefix(r.GetString("ciphertext"), "v1:") {
			t.Fatalf("%s isn't stored encrypted", r.GetString("key"))
		}
	}
}

func snapshotForKeys(namespace, volumeState string) *api.WatchResponse {
	return &api.WatchResponse{
		Volumes: []api.Volume{{ID: "v", NamespaceID: namespace, DesiredState: volumeState}},
		Drops:   []api.RepoDrop{{ID: "d", NamespaceID: namespace}},
	}
}

func TestBuildStageVariables(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	storeEnv(t, app, svc, "RUN_VAR", "at run", false)
	aead, err := envCipher(app, svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := platformkey.SealEnv(aead, svc.GetString("namespace"), svc.Id, "NPM_TOKEN", "build-only")
	if err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "env_vars", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "key": "NPM_TOKEN", "ciphertext": sealed, "secret": true, "stage": "build"})

	run, err := serviceEnv(app, svc, rel, nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if run["RUN_VAR"] != "at run" {
		t.Fatalf("run env RUN_VAR = %q", run["RUN_VAR"])
	}
	if _, leaked := run["NPM_TOKEN"]; leaked {
		t.Fatal("a build variable reached the running service")
	}
	build, err := serviceEnv(app, svc, rel, nil, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if build["RUN_VAR"] != "at run" || build["NPM_TOKEN"] != "build-only" {
		t.Fatalf("build env = %q, %q", build["RUN_VAR"], build["NPM_TOKEN"])
	}
}

func TestPutEnvStages(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, err := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	if err != nil {
		t.Fatal(err)
	}
	token, err := user.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	factory := func(testing.TB) *tests.TestApp { return app }
	put := func(name, body string, status int, want ...string) {
		t.Helper()
		(&tests.ApiScenario{
			Name: name, Method: http.MethodPut, URL: "/api/services/" + svc.Id + "/env",
			Body:            strings.NewReader(body),
			Headers:         map[string]string{"Authorization": token, "Content-Type": "application/json"},
			ExpectedStatus:  status,
			ExpectedContent: want,
			TestAppFactory:  factory, DisableTestAppCleanup: true,
		}).Test(t)
	}
	version := func() int {
		t.Helper()
		s, err := app.FindRecordById("services", svc.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s.GetInt("env_version")
	}
	start := version()
	put("a build variable doesn't roll the cells", `{"vars": [{"key": "NPM_TOKEN", "value": "t0ken", "secret": true, "stage": "build"}]}`, 200, `"changed":true`)
	if version() != start {
		t.Fatal("a build variable rolled the cells")
	}
	put("a run variable rolls them, and omitting a stage keeps it", `{"vars": [{"key": "NPM_TOKEN", "value": null, "secret": true}, {"key": "LOG_LEVEL", "value": "info"}]}`, 200, `"deployment"`)
	if version() != start+1 {
		t.Fatal("a run variable didn't roll the cells")
	}
	row, err := app.FindFirstRecordByFilter("env_vars", "key = 'NPM_TOKEN'")
	if err != nil || recordEnvStage(row) != envStageBuild {
		t.Fatalf("stage = %q, %v", row.GetString("stage"), err)
	}
	if got := storedEnv(t, app, svc.Id, "NPM_TOKEN"); got != "t0ken" {
		t.Fatalf("value = %q", got)
	}
	row, _ = app.FindFirstRecordByFilter("env_vars", "key = 'LOG_LEVEL'")
	if recordEnvStage(row) != envStageRun {
		t.Fatalf("a new variable's stage = %q", row.GetString("stage"))
	}
	put("moving a variable from build to run rolls them", `{"vars": [{"key": "NPM_TOKEN", "value": null, "secret": true, "stage": "run"}, {"key": "LOG_LEVEL", "value": null}]}`, 200, `"deployment"`)
	if version() != start+2 {
		t.Fatal("moving to run didn't roll the cells")
	}
	put("removing a build variable doesn't", `{"vars": [{"key": "BUILD_ONE", "value": "x", "stage": "build"}, {"key": "NPM_TOKEN", "value": null, "secret": true}, {"key": "LOG_LEVEL", "value": null}]}`, 200, `"changed":true`)
	before := version()
	put("removed", `{"vars": [{"key": "NPM_TOKEN", "value": null, "secret": true}, {"key": "LOG_LEVEL", "value": null}]}`, 200, `"changed":true`)
	if version() != before {
		t.Fatal("removing a build variable rolled the cells")
	}
	put("an unknown stage is refused", `{"vars": [{"key": "X", "value": "1", "stage": "later"}]}`, 400, "must be used at run or at build")
}
