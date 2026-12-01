package platform

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestAPIKeyExpandShowsNamesOnly(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	namespace := svc.GetString("namespace")
	edge := mustCreate(t, app, "edge_configs", map[string]any{"name": "waf", "config": map[string]any{"handler": "headers", "private_canary": "DO_NOT_EXPOSE"}})
	secret := mustCreate(t, app, "secrets", map[string]any{"namespace": namespace, "name": "Deploy token", "kind": "git_https", "username": "deploy"})
	if _, err := app.DB().NewQuery("UPDATE services SET edge_configs = {:e}, git_secret = {:s} WHERE id = {:id}").
		Bind(map[string]any{"e": `["` + edge.Id + `"]`, "s": secret.Id, "id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	key := issueKey(t, app, userToken(t, app, "erin"), namespace, levelRead).Token
	list := "/api/collections/services/records"
	raw := activityCall(t, app, key, "GET", list+"?expand=runtime,tier,edge_configs,git_secret&fields=*,expand.edge_configs.config", "", 200)
	var page struct {
		Items []struct {
			Runtime string
			Expand  map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(raw, &page); err != nil || len(page.Items) != 1 {
		t.Fatalf("invalid page: %s", raw)
	}
	expand := page.Items[0].Expand
	for relation, want := range map[string]string{"runtime": `"name":"none"`, "tier": `"name":"ax1"`, "edge_configs": `"name":"waf"`, "git_secret": `"name":"Deploy token"`} {
		if !strings.Contains(string(expand[relation]), want) {
			t.Errorf("%s: want %s in %s", relation, want, expand[relation])
		}
	}
	// Expanded records carry only their ID and name, whatever fields the client asked for.
	for _, leak := range []string{"DO_NOT_EXPOSE", "private_canary", "username", "cpu", "example_entrypoint"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("expansion exposed %q: %s", leak, raw)
		}
	}
	activityCall(t, app, key, "GET", list+"/"+svc.Id+"?expand=runtime", "", 200)
	activityCall(t, app, key, "GET", list+"?expand=namespace", "", 400)
	activityCall(t, app, key, "GET", list+"?expand=runtime.pools", "", 400)
	// The related collections stay closed to keys in the records API.
	for _, collection := range []string{"runtimes", "tiers", "edge_configs", "secrets"} {
		activityCall(t, app, key, "GET", "/api/collections/"+collection+"/records", "", 403)
	}

	// Another namespace's secret is never expanded.
	other, err := newUser(t, app, "expand-stranger")
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := app.FindFirstRecordByData("namespaces", "personal_for", other.Id)
	if err != nil {
		t.Fatal(err)
	}
	theirs := mustCreate(t, app, "secrets", map[string]any{"namespace": foreign.Id, "name": "Their token", "kind": "git_https"})
	if _, err := app.DB().NewQuery("UPDATE services SET git_secret = {:s} WHERE id = {:id}").Bind(map[string]any{"s": theirs.Id, "id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	raw = activityCall(t, app, key, "GET", list+"?expand=git_secret", "", 200)
	if strings.Contains(string(raw), "Their token") {
		t.Fatalf("expanded another namespace's secret: %s", raw)
	}
}
