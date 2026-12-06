package platform

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// issueUserKey creates a user API key as the given session.
func issueUserKey(t *testing.T, app *tests.TestApp, session, level string, namespaces ...string) createdAPIKey {
	t.Helper()
	scope := `"all_namespaces":true`
	if len(namespaces) != 0 {
		ids, _ := json.Marshal(namespaces)
		scope = `"namespaces":` + string(ids)
	}
	body := fmt.Sprintf(`{"name":"laptop-%s","level":%q,%s}`, level, level, scope)
	return decodeAPIKey(t, activityCall(t, app, session, "POST", "/api/account/api-keys", body, 201))
}

func listedIDs(t *testing.T, raw []byte) []string {
	t.Helper()
	var page struct{ Items []struct{ ID string } }
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatalf("invalid list: %s", raw)
	}
	ids := []string{}
	for _, item := range page.Items {
		ids = append(ids, item.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestUserAPIKeyManagement(t *testing.T) {
	app := newApp(t)
	acme, sessions := sharedNamespaceFixture(t, app)
	other := mustCreate(t, app, "namespaces", map[string]any{"slug": "other", "kind": "shared"})
	const keys = "/api/account/api-keys"

	activityCall(t, app, "", "GET", keys, "", 401)
	activityCall(t, app, sessions["developer"], "POST", keys, `{"name":"laptop","level":"read"}`, 400)
	activityCall(t, app, sessions["developer"], "POST", keys, `{"name":"laptop","level":"read","namespaces":[]}`, 400)
	activityCall(t, app, sessions["developer"], "POST", keys, fmt.Sprintf(`{"name":"laptop","level":"read","namespaces":[%q]}`, other.Id), 400)

	all := issueUserKey(t, app, sessions["developer"], levelDelete)
	chosen := issueUserKey(t, app, sessions["developer"], levelWrite, acme.Id, acme.Id)
	if !all.AllNamespaces || len(all.Namespaces) != 0 || all.Namespace != "" || !strings.HasPrefix(all.Token, apiKeyPrefix+all.ID+".") {
		t.Fatalf("unexpected all-namespaces key: %+v", all.apiKeyInfo)
	}
	if chosen.AllNamespaces || !slices.Equal(chosen.Namespaces, []string{acme.Id}) {
		t.Fatalf("unexpected chosen-namespace key: %+v", chosen.apiKeyInfo)
	}

	var listed []apiKeyInfo
	if err := json.Unmarshal(activityCall(t, app, sessions["developer"], "GET", keys, "", 200), &listed); err != nil || len(listed) != 2 {
		t.Fatalf("unexpected user key list: %v %+v", err, listed)
	}
	// User keys are not the namespace's keys, and only their user manages them.
	if raw := activityCall(t, app, sessions["owner"], "GET", "/api/namespaces/"+acme.Id+"/api-keys", "", 200); string(raw) != "[]" {
		t.Fatalf("user keys listed as namespace keys: %s", raw)
	}
	if raw := activityCall(t, app, sessions["owner"], "GET", keys, "", 200); string(raw) != "[]" {
		t.Fatalf("another user's keys listed: %s", raw)
	}
	activityCall(t, app, sessions["owner"], "PATCH", keys+"/"+chosen.ID, `{"level":"delete"}`, 404)
	activityCall(t, app, sessions["owner"], "DELETE", keys+"/"+chosen.ID, "", 404)
	activityCall(t, app, sessions["owner"], "DELETE", "/api/namespaces/"+acme.Id+"/api-keys/"+chosen.ID, "", 404)

	// A key can't manage keys.
	activityCall(t, app, all.Token, "GET", keys, "", 403)

	updated := activityCall(t, app, sessions["developer"], "PATCH", keys+"/"+chosen.ID, `{"name":"ci","all_namespaces":true}`, 200)
	var info apiKeyInfo
	if err := json.Unmarshal(updated, &info); err != nil || info.Name != "ci" || !info.AllNamespaces || len(info.Namespaces) != 0 {
		t.Fatalf("unexpected update: %s", updated)
	}
	activityCall(t, app, sessions["developer"], "PATCH", keys+"/"+chosen.ID, `{"all_namespaces":false}`, 400)
	activityCall(t, app, sessions["developer"], "DELETE", keys+"/"+chosen.ID, "", 204)
	activityCall(t, app, chosen.Token, "GET", "/api/namespaces/"+acme.Id+"/usage", "", 401)

	// Account changes record no namespace activity. The owner's refused revoke through the
	// namespace's own route is recorded there as a failure.
	events, err := app.FindRecordsByFilter("activity_events", "action ~ 'api_key' && result != 'failed'", "", 0, 0)
	if err != nil || len(events) != 0 {
		t.Fatalf("user key management recorded namespace activity: %v %d", err, len(events))
	}
}

func TestUserAPIKeyAccess(t *testing.T) {
	app := newApp(t)
	acme, sessions := sharedNamespaceFixture(t, app)
	developer, err := app.FindFirstRecordByData("users", "handle", "acme-developer")
	if err != nil {
		t.Fatal(err)
	}
	personal, err := app.FindFirstRecordByData("namespaces", "personal_for", developer.Id)
	if err != nil {
		t.Fatal(err)
	}
	// The developer only views beta, and is not in gamma.
	beta := mustCreate(t, app, "namespaces", map[string]any{"slug": "beta", "kind": "shared"})
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": beta.Id, "user": developer.Id, "role": "viewer"})
	gamma := mustCreate(t, app, "namespaces", map[string]any{"slug": "gamma", "kind": "shared"})

	all := issueUserKey(t, app, sessions["developer"], levelDelete)
	acmeOnly := issueUserKey(t, app, sessions["developer"], levelWrite, acme.Id)
	readOnly := issueUserKey(t, app, sessions["developer"], levelRead)

	const namespaces = "/api/collections/namespaces/records"
	const networks = "/api/collections/networks/records"
	usage := func(ns *core.Record) string { return "/api/namespaces/" + ns.Id + "/usage" }
	network := func(ns *core.Record, name, cidr string) string {
		return fmt.Sprintf(`{"namespace":%q,"name":%q,"ip_range":%q,"region":%q}`, ns.Id, name, cidr, testRegion(t, app).Id)
	}

	// Lists span the user's namespaces, or the one named by the namespace parameter.
	want := []string{acme.Id, beta.Id, personal.Id}
	slices.Sort(want)
	if got := listedIDs(t, activityCall(t, app, all.Token, "GET", namespaces, "", 200)); !slices.Equal(got, want) {
		t.Fatalf("all-namespaces key lists %v, want %v", got, want)
	}
	if got := listedIDs(t, activityCall(t, app, acmeOnly.Token, "GET", namespaces, "", 200)); !slices.Equal(got, []string{acme.Id}) {
		t.Fatalf("chosen-namespace key lists %v", got)
	}
	if got := listedIDs(t, activityCall(t, app, all.Token, "GET", namespaces+"?namespace="+beta.Id, "", 200)); !slices.Equal(got, []string{beta.Id}) {
		t.Fatalf("namespace parameter lists %v", got)
	}
	activityCall(t, app, all.Token, "GET", namespaces+"?namespace="+gamma.Id, "", 404)
	activityCall(t, app, acmeOnly.Token, "GET", namespaces+"?namespace="+personal.Id, "", 404)
	activityCall(t, app, all.Token, "GET", namespaces+"/"+gamma.Id, "", 404)

	// Routes reach only namespaces the key covers and the user belongs to.
	activityCall(t, app, all.Token, "GET", usage(acme), "", 200)
	activityCall(t, app, all.Token, "GET", usage(beta), "", 200)
	activityCall(t, app, all.Token, "GET", usage(personal), "", 200)
	activityCall(t, app, all.Token, "GET", usage(gamma), "", 404)
	activityCall(t, app, acmeOnly.Token, "GET", usage(personal), "", 404)

	// Writes need both the key's level and the user's role.
	raw := activityCall(t, app, all.Token, "POST", networks, network(acme, "backend", "10.61.0.0/24"), 200)
	var created struct{ ID string }
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("invalid created network: %s", raw)
	}
	activityCall(t, app, readOnly.Token, "POST", networks, network(acme, "a", "10.62.0.0/24"), 403)
	// PocketBase refuses a create its rule denies with 400, and hides the rest with 404.
	activityCall(t, app, all.Token, "POST", networks, network(beta, "b", "10.63.0.0/24"), 400)
	activityCall(t, app, all.Token, "POST", networks, network(gamma, "c", "10.64.0.0/24"), 404)
	activityCall(t, app, acmeOnly.Token, "DELETE", networks+"/"+created.ID, "", 403)
	var spare struct{ ID string }
	if err := json.Unmarshal(activityCall(t, app, all.Token, "POST", networks, network(acme, "spare", "10.65.0.0/24"), 200), &spare); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "DELETE", networks+"/"+spare.ID, "", 204)
	// A service's Git secret expands by name for a member's key.
	if raw := activityCall(t, app, all.Token, "GET", "/api/collections/services/records?namespace="+acme.Id+"&expand=git_secret", "", 200); !strings.Contains(string(raw), `"items"`) {
		t.Fatalf("unexpected service list: %s", raw)
	}
	// A developer can't manage members, whatever the key's level.
	activityCall(t, app, all.Token, "POST", "/api/namespaces/"+acme.Id+"/members", `{"handle":"acme-viewer","role":"developer"}`, 403)
	viewer, err := app.FindFirstRecordByData("users", "handle", "acme-viewer")
	if err != nil {
		t.Fatal(err)
	}
	membership, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": acme.Id, "u": viewer.Id})
	if err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "PATCH", "/api/collections/namespace_members/records/"+membership.Id, `{"role":"developer"}`, 404)

	// Activity names the key and its user.
	event, err := app.FindFirstRecordByFilter("activity_events", "action = 'network.created'")
	if err != nil || event.GetString("actor_kind") != "api_key" || event.GetString("actor_id") != all.ID || !strings.Contains(event.GetString("actor_label"), "acme-developer") {
		t.Fatalf("unexpected attribution: %v %s", err, activityJSON(event))
	}

	// Role changes apply to the next request.
	devMembership, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": acme.Id, "u": developer.Id})
	if err != nil {
		t.Fatal(err)
	}
	devMembership.Set("role", "viewer")
	if err := app.Save(devMembership); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "DELETE", networks+"/"+created.ID, "", 404)
	if err := app.Delete(devMembership); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "GET", usage(acme), "", 404)
	activityCall(t, app, acmeOnly.Token, "GET", namespaces, "", 200)

	// A superadmin's key still reaches only memberships.
	developer.Set("superadmin", true)
	if err := app.Save(developer); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "GET", usage(gamma), "", 404)

	// The key stops while the account is disabled.
	developer.Set("approved", false)
	if err := app.Save(developer); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, all.Token, "GET", usage(personal), "", 401)
}
