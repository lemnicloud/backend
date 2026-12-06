package platform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

type createdAPIKey struct {
	apiKeyInfo
	Token string `json:"token"`
}

func decodeAPIKey(t *testing.T, raw []byte) createdAPIKey {
	t.Helper()
	var key createdAPIKey
	if err := json.Unmarshal(raw, &key); err != nil {
		t.Fatal(err)
	}
	return key
}

// issueKey creates a namespace API key as the given session.
func issueKey(t *testing.T, app *tests.TestApp, session, namespace, level string) createdAPIKey {
	t.Helper()
	body := fmt.Sprintf(`{"name":"ci-%s","level":%q}`, level, level)
	return decodeAPIKey(t, activityCall(t, app, session, "POST", "/api/namespaces/"+namespace+"/api-keys", body, 201))
}

func sharedNamespaceFixture(t *testing.T, app *tests.TestApp) (ns *core.Record, sessions map[string]string) {
	t.Helper()
	ns = mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	sessions = map[string]string{}
	for _, role := range []string{"owner", "admin", "developer", "viewer"} {
		user, err := newUser(t, app, "acme-"+role)
		if err != nil {
			t.Fatal(err)
		}
		mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": user.Id, "role": role})
		sessions[role] = userToken(t, app, "acme-"+role)
	}
	ns, err := app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	return ns, sessions
}

func TestNamespaceAPIKeyManagement(t *testing.T) {
	app := newApp(t)
	ns, sessions := sharedNamespaceFixture(t, app)
	keys := "/api/namespaces/" + ns.Id + "/api-keys"
	usage := "/api/namespaces/" + ns.Id + "/usage"

	// Only owners and admins manage keys. Everyone else sees no namespace.
	activityCall(t, app, "", "POST", keys, `{"name":"CI","level":"read"}`, 401)
	activityCall(t, app, sessions["developer"], "GET", keys, "", 404)
	activityCall(t, app, sessions["developer"], "POST", keys, `{"name":"CI","level":"read"}`, 404)
	activityCall(t, app, sessions["admin"], "POST", keys, `{"name":" ","level":"read"}`, 400)
	activityCall(t, app, sessions["admin"], "POST", keys, `{"name":"CI","level":"admin"}`, 400)

	created := decodeAPIKey(t, activityCall(t, app, sessions["admin"], "POST", keys, `{"name":" CI ","level":"read"}`, 201))
	if created.ID == "" || created.Name != "CI" || created.Namespace != ns.Id || created.Level != "read" || created.CreatedBy == "" || !strings.HasPrefix(created.Token, apiKeyPrefix+created.ID+".") {
		t.Fatalf("missing API key or metadata: %+v", created.apiKeyInfo)
	}
	if want := apiKeyPrefix + created.ID[:5] + "…" + created.Token[len(created.Token)-4:]; created.Preview != want {
		t.Fatalf("preview %q, want %q", created.Preview, want)
	}
	stored, err := app.FindRecordById(apiKeysCollection, created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hash := stored.GetString("token_hash"); len(hash) != 64 || strings.Contains(created.Token, hash) {
		t.Fatal("expected a stored digest distinct from the token")
	}
	list := activityCall(t, app, sessions["owner"], "GET", keys, "", 200)
	var listed []apiKeyInfo
	if err := json.Unmarshal(list, &listed); err != nil || len(listed) != 1 || listed[0].ID != created.ID || strings.Contains(string(list), created.Token) || strings.Contains(string(list), "token") {
		t.Fatalf("API key list must expose metadata only: %s", list)
	}
	// The records API never exposes keys, to users or keys.
	activityCall(t, app, sessions["owner"], "GET", "/api/collections/api_keys/records", "", 403)
	activityCall(t, app, created.Token, "GET", "/api/collections/api_keys/records", "", 403)
	// A key can't manage keys, whatever its level.
	activityCall(t, app, created.Token, "GET", keys, "", 403)
	activityCall(t, app, created.Token, "POST", keys, `{"name":"more","level":"delete"}`, 403)

	activityCall(t, app, created.Token, "GET", usage, "", 200)
	activityCall(t, app, "Bearer "+created.Token, "GET", usage, "", 200)
	activityCall(t, app, apiKeyPrefix+created.ID+"."+strings.Repeat("0", 64), "GET", usage, "", 401)
	if used, _ := app.FindRecordById(apiKeysCollection, created.ID); used.GetDateTime("last_used_at").IsZero() {
		t.Fatal("expected the key's last use to be recorded")
	}

	updated := activityCall(t, app, sessions["admin"], "PATCH", keys+"/"+created.ID, `{"level":"write"}`, 200)
	if !strings.Contains(string(updated), `"level":"write"`) {
		t.Fatalf("level not changed: %s", updated)
	}
	activityCall(t, app, sessions["developer"], "PATCH", keys+"/"+created.ID, `{"level":"delete"}`, 404)

	// A key belongs to the namespace, not to the person who made it.
	admin, err := app.FindFirstRecordByData("users", "handle", "acme-admin")
	if err != nil {
		t.Fatal(err)
	}
	membership, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": ns.Id, "u": admin.Id})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(membership); err != nil {
		t.Fatal(err)
	}
	admin.SetPassword("a different correct horse")
	if err := app.Save(admin); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, created.Token, "GET", usage, "", 200)

	activityCall(t, app, sessions["owner"], "DELETE", keys+"/"+created.ID, "", 204)
	activityCall(t, app, created.Token, "GET", usage, "", 401)

	events, err := app.FindAllRecords("activity_events")
	if err != nil {
		t.Fatal(err)
	}
	actions := []string{}
	for _, event := range events {
		actions = append(actions, event.GetString("action"))
		if strings.Contains(string(activityJSON(event)), created.Token) || strings.Contains(string(activityJSON(event)), stored.GetString("token_hash")) {
			t.Fatal("API key token leaked into activity")
		}
	}
	for _, want := range []string{"api_key.created", "api_key.updated", "api_key.revoked"} {
		if !strings.Contains(strings.Join(actions, " "), want) {
			t.Fatalf("missing %s in %v", want, actions)
		}
	}
}

func TestAPIKeyLevelsAndNamespaceScope(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	runtime, err := app.FindRecordById("runtime_versions", rel.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	runtime.Set("status", "ready")
	if err := app.Save(runtime); err != nil {
		t.Fatal(err)
	}
	namespace := svc.GetString("namespace")
	session := userToken(t, app, "erin")
	readKey := issueKey(t, app, session, namespace, levelRead)
	writeKey := issueKey(t, app, session, namespace, levelWrite)
	deleteKey := issueKey(t, app, session, namespace, levelDelete)

	stranger, err := newUser(t, app, "key-stranger")
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.FindFirstRecordByData("namespaces", "personal_for", stranger.Id)
	if err != nil {
		t.Fatal(err)
	}
	otherKey := issueKey(t, app, userToken(t, app, "key-stranger"), other.Id, levelDelete)

	const namespaces = "/api/collections/namespaces/records"
	const networks = "/api/collections/networks/records"
	service := "/api/collections/services/records/" + svc.Id
	usage := "/api/namespaces/" + namespace + "/usage"
	deploy := "/api/services/" + svc.Id + "/deploy"

	// Read: view only, inside the key's namespace.
	activityCall(t, app, readKey.Token, "GET", usage, "", 200)
	activityCall(t, app, readKey.Token, "GET", service, "", 200)
	// Running a command in a service, or opening a shell, needs Write.
	activityCall(t, app, readKey.Token, "POST", "/api/services/"+svc.Id+"/exec", `{"command":"true"}`, 403)
	activityCall(t, app, readKey.Token, "POST", "/api/services/"+svc.Id+"/shell", "", 403)
	// A Write key gets past access; this fixture has no running cell to run it in.
	activityCall(t, app, writeKey.Token, "POST", "/api/services/"+svc.Id+"/exec", `{"command":"true"}`, 400)
	list := activityCall(t, app, readKey.Token, "GET", namespaces+"?page=1&perPage=100", "", 200)
	var page struct{ Items []struct{ ID string } }
	if err := json.Unmarshal(list, &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != namespace {
		t.Fatalf("unexpected scoped namespace list: %s", list)
	}
	activityCall(t, app, readKey.Token, "GET", namespaces+"?filter=id%21%3D%22%22", "", 400)
	activityCall(t, app, readKey.Token, "GET", service+"?expand=namespace", "", 400)
	activityCall(t, app, readKey.Token, "POST", deploy, "{}", 403)
	activityCall(t, app, readKey.Token, "POST", networks, fmt.Sprintf(`{"namespace":%q,"name":"a","ip_range":"10.51.0.0/24"}`, namespace), 403)
	// Reading operations is Read level, but running one changes the app, so it needs Write.
	activityCall(t, app, readKey.Token, "POST", "/api/services/"+svc.Id+"/operations/admin.password/invoke", "{}", 403)

	// Another namespace's key sees nothing here.
	activityCall(t, app, otherKey.Token, "GET", service, "", 404)
	activityCall(t, app, otherKey.Token, "GET", usage, "", 404)
	activityCall(t, app, otherKey.Token, "POST", deploy, "{}", 404)
	activityCall(t, app, otherKey.Token, "POST", networks, fmt.Sprintf(`{"namespace":%q,"name":"b","ip_range":"10.52.0.0/24"}`, namespace), 404)

	// Write: create, update and deploy, but not delete.
	activityCall(t, app, writeKey.Token, "POST", deploy, "{}", 200)
	activityCall(t, app, writeKey.Token, "POST", networks+"?expand=namespace", fmt.Sprintf(`{"namespace":%q,"name":"a","ip_range":"10.51.0.0/24"}`, namespace), 400)
	raw := activityCall(t, app, writeKey.Token, "POST", networks, fmt.Sprintf(`{"namespace":%q,"name":"backend","ip_range":"10.51.0.0/24","region":%q}`, namespace, testRegion(t, app).Id), 200)
	var network struct{ ID string }
	if err := json.Unmarshal(raw, &network); err != nil || network.ID == "" {
		t.Fatalf("invalid created network: %s", raw)
	}
	activityCall(t, app, writeKey.Token, "PATCH", networks+"/"+network.ID, `{"vxlan_id":123}`, 403)
	activityCall(t, app, writeKey.Token, "PATCH", service, fmt.Sprintf(`{"namespace":%q}`, other.Id), 404)
	activityCall(t, app, writeKey.Token, "PATCH", service, `{"git_generation":123}`, 400)
	activityCall(t, app, writeKey.Token, "PATCH", service, `{"cell_count":2}`, 200)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	part, err := form.CreateFormFile("favicon", "favicon.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("\x89PNG\r\n\x1a\n"))
	_ = form.Close()
	(&tests.ApiScenario{Name: "multipart favicon", Method: "PATCH", URL: service, Body: &upload, Headers: map[string]string{"Authorization": writeKey.Token, "Content-Type": form.FormDataContentType()}, ExpectedStatus: 400, ExpectedContent: []string{"favicon"}, TestAppFactory: func(testing.TB) *tests.TestApp { return app }, DisableTestAppCleanup: true}).Test(t)
	activityCall(t, app, writeKey.Token, "DELETE", networks+"/"+network.ID, "", 403)
	activityCall(t, app, writeKey.Token, "POST", "/api/namespaces/"+namespace+"/secrets", `{"kind":"git_https","name":"Deploy token","password":"secret_canary_123"}`, 200)

	// Delete: removes resources, never the namespace.
	activityCall(t, app, deleteKey.Token, "DELETE", namespaces+"/"+namespace, "", 403)
	activityCall(t, app, deleteKey.Token, "POST", namespaces, `{"slug":"made-by-key","kind":"shared"}`, 403)
	activityCall(t, app, otherKey.Token, "DELETE", networks+"/"+network.ID, "", 404)
	activityCall(t, app, deleteKey.Token, "DELETE", networks+"/"+network.ID, "", 204)

	// Routes that only accept users refuse every key.
	for _, call := range [][2]string{
		{"POST", "/api/volumes/volume000000001/files"},
		{"PUT", "/api/volumes/volume000000001/files/upload"},
		{"POST", "/api/volumes/volume000000001/files/download"},
		{"POST", "/api/volumes/volume000000001/files/uploads"},
		{"DELETE", "/api/volumes/volume000000001/files/uploads/upload000000001"},
		{"POST", "/api/credits/redeem"},
		{"GET", "/api/monitoring/services/" + svc.Id},
		{"POST", "/api/namespaces/" + namespace + "/backup-connections/google-drive"},
		{"POST", "/api/collections/users/auth-refresh"},
		{"PATCH", "/api/collections/users/records/" + svc.Id},
		{"POST", "/api/files/token"},
		{"POST", "/api/batch"},
	} {
		activityCall(t, app, deleteKey.Token, call[0], call[1], "{}", 403)
	}

	events, err := app.FindAllRecords("activity_events")
	if err != nil {
		t.Fatal(err)
	}
	attributed := map[string]string{}
	for _, event := range events {
		if event.GetString("namespace") == other.Id && event.GetString("actor_kind") == "api_key" {
			t.Fatalf("a rejected key request was recorded in another namespace: %s", activityJSON(event))
		}
		if event.GetString("actor_kind") == "api_key" {
			attributed[event.GetString("action")] = event.GetString("actor_id")
		}
		if strings.Contains(string(activityJSON(event)), "secret_canary") {
			t.Fatal("secret leaked into activity")
		}
	}
	if attributed["deployment.requested"] != writeKey.ID || attributed["network.created"] != writeKey.ID || attributed["network.deleted"] != deleteKey.ID {
		t.Fatalf("unexpected key attribution: %v", attributed)
	}
	deployment, err := app.FindFirstRecordByData("deployments", "service", svc.Id)
	if err != nil || deployment.GetString("created_by") != "" {
		t.Fatalf("a key's deployment must not name a user: %v", err)
	}

	// A personal namespace's keys stop when its account is disabled.
	erin, err := app.FindFirstRecordByData("users", "handle", "erin")
	if err != nil {
		t.Fatal(err)
	}
	erin.Set("approved", false)
	if err := app.Save(erin); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, readKey.Token, "GET", usage, "", 401)
}

func TestAPIKeyMembersStopShortOfOwnership(t *testing.T) {
	app := newApp(t)
	ns, sessions := sharedNamespaceFixture(t, app)
	writeKey := issueKey(t, app, sessions["owner"], ns.Id, levelWrite)
	deleteKey := issueKey(t, app, sessions["owner"], ns.Id, levelDelete)
	if _, err := newUser(t, app, "newcomer"); err != nil {
		t.Fatal(err)
	}
	members := "/api/namespaces/" + ns.Id + "/members"
	activityCall(t, app, writeKey.Token, "POST", members, `{"handle":"newcomer","role":"owner"}`, 403)
	activityCall(t, app, writeKey.Token, "POST", members, `{"handle":"newcomer","role":"developer"}`, 201)
	newcomer, err := app.FindFirstRecordByData("users", "handle", "newcomer")
	if err != nil {
		t.Fatal(err)
	}
	membership, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": ns.Id, "u": newcomer.Id})
	if err != nil {
		t.Fatal(err)
	}
	record := "/api/collections/namespace_members/records/" + membership.Id
	activityCall(t, app, writeKey.Token, "PATCH", record, `{"role":"owner"}`, 403)
	activityCall(t, app, writeKey.Token, "PATCH", record, `{"role":"admin"}`, 200)
	activityCall(t, app, writeKey.Token, "DELETE", record, "", 403)
	owner, err := app.FindFirstRecordByData("users", "handle", "acme-owner")
	if err != nil {
		t.Fatal(err)
	}
	ownership, err := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": ns.Id, "u": owner.Id})
	if err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, deleteKey.Token, "PATCH", "/api/collections/namespace_members/records/"+ownership.Id, `{"role":"admin"}`, 403)
	activityCall(t, app, deleteKey.Token, "DELETE", "/api/collections/namespace_members/records/"+ownership.Id, "", 403)
	activityCall(t, app, deleteKey.Token, "DELETE", record, "", 204)
}

func TestAPIKeysActAsWebhookAndScheduleCreators(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	namespace := svc.GetString("namespace")
	session := userToken(t, app, "erin")
	writeKey := issueKey(t, app, session, namespace, levelWrite)
	raw := activityCall(t, app, writeKey.Token, "POST", "/api/services/"+svc.Id+"/webhooks", `{"kind":"generic","name":"CI"}`, 200)
	var created struct{ ID string }
	if err := json.Unmarshal(raw, &created); err != nil || created.ID == "" {
		t.Fatalf("invalid webhook: %s", raw)
	}
	hook, err := app.FindRecordById("webhooks", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if hook.GetString("created_by") != "" || hook.GetString("created_by_key") != writeKey.ID {
		t.Fatalf("webhook creator: user %q key %q", hook.GetString("created_by"), hook.GetString("created_by_key"))
	}
	if problem := webhookCreatorProblem(app, hook, svc); problem != "" {
		t.Fatalf("an active key's webhook was refused: %s", problem)
	}

	job := mustCreate(t, app, "scheduled_jobs", map[string]any{"namespace": namespace, "name": "Nightly", "kind": "volume.snapshot", "target_id": "volume000000001", "expression": "0 0 * * *", "timezone": "UTC", "run_as_key": writeKey.ID})
	if err := scheduledActor(app, job); err != nil {
		t.Fatalf("an active key's schedule was refused: %v", err)
	}

	activityCall(t, app, session, "PATCH", "/api/namespaces/"+namespace+"/api-keys/"+writeKey.ID, `{"level":"read"}`, 200)
	if webhookCreatorProblem(app, hook, svc) == "" || scheduledActor(app, job) == nil {
		t.Fatal("a Read key must not keep deploying or running schedules")
	}
	activityCall(t, app, session, "DELETE", "/api/namespaces/"+namespace+"/api-keys/"+writeKey.ID, "", 204)
	hook, _ = app.FindRecordById("webhooks", created.ID)
	job, _ = app.FindRecordById("scheduled_jobs", job.Id)
	if webhookCreatorProblem(app, hook, svc) == "" || scheduledActor(app, job) == nil {
		t.Fatal("a revoked key's webhook and schedule must stop")
	}
}
