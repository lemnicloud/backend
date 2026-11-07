package platform

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"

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
