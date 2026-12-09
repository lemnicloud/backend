package platform

import (
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func plainField(t testing.TB, app core.App, collection, id, field string) string {
	t.Helper()
	r, err := app.FindRecordById(collection, id)
	if err != nil {
		t.Fatal(err)
	}
	v, err := sealedValue(app, r, field)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestSealedServiceFields(t *testing.T) {
	app, svc, _ := domainFixture(t)
	const url = "https://git.example.com/tok3n-value/hello.git"
	loaded, err := app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	stored := loaded.GetString("repo_url_sealed")
	if stored == "" || strings.Contains(stored, "git.example.com") {
		t.Fatalf("repo URL isn't sealed: %q", stored)
	}

	// Saving for another reason keeps the value and its ciphertext.
	loaded.Set("cell_count", 2)
	if err := app.Save(loaded); err != nil {
		t.Fatal(err)
	}
	loaded, _ = app.FindRecordById("services", svc.Id)
	if loaded.GetString("repo_url_sealed") != stored {
		t.Fatal("an unrelated save rewrote the ciphertext")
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
	path := "/api/collections/services/records/" + svc.Id
	(&tests.ApiScenario{
		Name: "update through the records API", Method: http.MethodPatch, URL: path,
		Body:               strings.NewReader(`{"repo_url": "` + url + `", "repo_url_sealed": "v1:forged"}`),
		Headers:            map[string]string{"Authorization": token, "Content-Type": "application/json"},
		ExpectedStatus:     200,
		ExpectedContent:    []string{`"repo_url":"` + url + `"`, `"source_code":""`},
		NotExpectedContent: []string{"_sealed"},
		TestAppFactory:     factory, DisableTestAppCleanup: true,
	}).Test(t)
	if got := plainField(t, app, "services", svc.Id, "repo_url"); got != url {
		t.Fatalf("stored URL = %q", got)
	}
	loaded, _ = app.FindRecordById("services", svc.Id)
	if strings.Contains(loaded.GetString("repo_url_sealed"), "tok3n") || loaded.GetString("repo_url_sealed") == "v1:forged" {
		t.Fatalf("sealed = %q", loaded.GetString("repo_url_sealed"))
	}
	for _, scenario := range []tests.ApiScenario{
		{Name: "view", URL: path},
		{Name: "list", URL: "/api/collections/services/records"},
	} {
		scenario.Method = http.MethodGet
		scenario.Headers = map[string]string{"Authorization": token}
		scenario.ExpectedStatus = 200
		scenario.ExpectedContent = []string{`"repo_url":"` + url + `"`}
		scenario.NotExpectedContent = []string{"_sealed"}
		scenario.TestAppFactory = factory
		scenario.DisableTestAppCleanup = true
		scenario.Test(t)
	}
	// A body without the field keeps it, and validation still sees the stored value.
	(&tests.ApiScenario{
		Name: "update another field", Method: http.MethodPatch, URL: path,
		Body:            strings.NewReader(`{"entrypoint": "./bin/other"}`),
		Headers:         map[string]string{"Authorization": token, "Content-Type": "application/json"},
		ExpectedStatus:  200,
		ExpectedContent: []string{`"repo_url":"` + url + `"`},
		TestAppFactory:  factory, DisableTestAppCleanup: true,
	}).Test(t)
	(&tests.ApiScenario{
		Name: "an invalid URL is refused", Method: http.MethodPatch, URL: path,
		Body:            strings.NewReader(`{"repo_url": "ftp://nope"}`),
		Headers:         map[string]string{"Authorization": token, "Content-Type": "application/json"},
		ExpectedStatus:  400,
		ExpectedContent: []string{"validation_repo_url"},
		TestAppFactory:  factory, DisableTestAppCleanup: true,
	}).Test(t)
	if got := plainField(t, app, "services", svc.Id, "repo_url"); got != url {
		t.Fatalf("a refused update changed the URL to %q", got)
	}
}

func TestSealedValueMovedToAnotherRecordFails(t *testing.T) {
	app, svc, _ := domainFixture(t)
	other := mustCreate(t, app, "services", map[string]any{"namespace": svc.GetString("namespace"), "name": "other", "type": "web", "port": 3000,
		"repo_url": "https://git.example.com/other.git", "runtime": svc.GetString("runtime"), "entrypoint": "./x", "tier": svc.GetString("tier"), "cell_count": 0})
	from, _ := app.FindRecordById("services", svc.Id)
	to, _ := app.FindRecordById("services", other.Id)
	to.Set("repo_url_sealed", from.GetString("repo_url_sealed"))
	if _, err := sealedValue(app, to, "repo_url"); err == nil {
		t.Fatal("a ciphertext opened on another record")
	}
}

func TestSealedFieldRequestedForRealtime(t *testing.T) {
	event := func(context, fields string) *core.RecordEnrichEvent {
		return &core.RecordEnrichEvent{RequestInfo: &core.RequestInfo{Context: context, Query: map[string]string{"fields": fields}}}
	}
	cases := []struct {
		name  string
		event *core.RecordEnrichEvent
		field string
		want  bool
	}{
		{"realtime without a fields list", event(core.RequestInfoContextRealtime, ""), "source_code", true},
		{"realtime minimal fields", event(core.RequestInfoContextRealtime, "id,namespace,parent"), "source_code", false},
		{"realtime field requested", event(core.RequestInfoContextRealtime, "id,source_code"), "source_code", true},
		{"realtime wildcard", event(core.RequestInfoContextRealtime, "*"), "source_code", true},
		{"normal request with minimal fields", event(core.RequestInfoContextDefault, "id,namespace"), "source_code", true},
	}
	for _, tc := range cases {
		if got := sealedFieldRequested(tc.event, tc.field); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestRealtimeEnrichSkipsUnrequestedSealedFields(t *testing.T) {
	app, svc, _ := domainFixture(t)
	url := plainField(t, app, "services", svc.Id, "repo_url")
	enrich := func(fields string) *core.Record {
		t.Helper()
		record, err := app.FindRecordById("services", svc.Id)
		if err != nil {
			t.Fatal(err)
		}
		event := &core.RecordEnrichEvent{
			App: app, Record: record,
			RequestInfo: &core.RequestInfo{Context: core.RequestInfoContextRealtime, Query: map[string]string{"fields": fields}},
		}
		if err := app.OnRecordEnrich().Trigger(event, func(*core.RecordEnrichEvent) error { return nil }); err != nil {
			t.Fatal(err)
		}
		return record
	}
	if record := enrich("id,namespace,parent"); record.GetRaw("repo_url") != nil {
		t.Fatal("a minimal realtime subscription decrypted repo_url")
	}
	if record := enrich("id,repo_url"); record.GetString("repo_url") != url {
		t.Fatalf("a subscription that asked for repo_url got %q", record.GetString("repo_url"))
	}
}

func TestSealedStorageCredentialCanBeReloaded(t *testing.T) {
	app, svc, _ := domainFixture(t)
	row := mustCreate(t, app, "secrets", map[string]any{"namespace": svc.GetString("namespace"), "name": "k", "kind": "s3", "access_key_id": "acabc", "secret": "s3cret-key"})
	loaded, _ := app.FindRecordById("secrets", row.Id)
	if s := loaded.GetString("secret_sealed"); s == "" || strings.Contains(s, "s3cret") {
		t.Fatalf("secret isn't sealed: %q", s)
	}
	secret, err := sealedValue(app, loaded, "secret")
	if err != nil || secret != "s3cret-key" || loaded.GetString("namespace") != svc.GetString("namespace") {
		t.Fatal("persisted credential cannot be decrypted", err)
	}
}
