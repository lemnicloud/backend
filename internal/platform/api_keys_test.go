package platform

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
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

func TestAPIKeyLifecycleAndPermissions(t *testing.T) {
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
	user, err := newUser(t, app, "api-key-user")
	if err != nil {
		t.Fatal(err)
	}
	other, err := newUser(t, app, "api-key-other")
	if err != nil {
		t.Fatal(err)
	}
	sessionToken := func(user *core.Record) string {
		t.Helper()
		token, err := user.NewAuthToken()
		if err != nil {
			t.Fatal(err)
		}
		return token
	}
	const keys = "/api/account/keys"
	session := sessionToken(user)
	otherSession := sessionToken(other)
	namespace := svc.GetString("namespace")
	personal, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	input := func(permission string) string {
		return fmt.Sprintf(`{"name":" CI ","namespace":%q,"permission":%q}`, namespace, permission)
	}
	activityCall(t, app, "", "POST", keys, `{"name":"CI"}`, 401)
	activityCall(t, app, session, "POST", keys, `{"name":" "}`, 400)
	activityCall(t, app, session, "POST", keys, input("manage"), 400)
	activityCall(t, app, session, "POST", keys, input("read"), 404)
	member := mustCreate(t, app, "namespace_members", map[string]any{"namespace": namespace, "user": user.Id, "role": "viewer"})
	activityCall(t, app, session, "POST", keys, input("deploy"), 403)
	created := decodeAPIKey(t, activityCall(t, app, session, "POST", keys, input("read"), 201))
	if created.ID == "" || created.Name != "CI" || created.Namespace != namespace || created.Permission != "read" || created.Created == "" || !strings.HasPrefix(created.Token, apiKeyPrefix+created.ID+".") {
		t.Fatal("missing API key or metadata")
	}
	key, err := app.FindRecordById("api_keys", created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored := key.GetString("token_hash"); len(stored) != 64 || strings.Contains(created.Token, stored) {
		t.Fatal("expected a stored digest distinct from the token")
	}
	prefix := apiKeyPrefix + created.ID[:5] + "…"
	wantPreview := prefix + created.Token[len(created.Token)-4:]
	if created.Preview != wantPreview {
		t.Fatal("expected the preview to match the beginning and end of the key")
	}
	list := activityCall(t, app, session, "GET", keys, "", 200)
	var listed []apiKeyInfo
	if err := json.Unmarshal(list, &listed); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(list), created.Token) || strings.Contains(string(list), "token") ||
		len(listed) != 1 || listed[0].ID != created.ID || listed[0].Preview != wantPreview {
		t.Fatal("API key list must expose metadata only")
	}
	key.Set("suffix", "")
	if err := app.Save(key); err != nil {
		t.Fatal(err)
	}
	list = activityCall(t, app, session, "GET", keys, "", 200)
	if err := json.Unmarshal(list, &listed); err != nil || len(listed) != 1 || listed[0].Preview != prefix {
		t.Fatal("existing keys without a stored ending should display their known prefix")
	}
	if list := activityCall(t, app, otherSession, "GET", keys, "", 200); string(list) != "[]" {
		t.Fatal("another user's API key appeared in the list")
	}
	activityCall(t, app, otherSession, "DELETE", keys+"/"+created.ID, "", 404)
	activityCall(t, app, session, "GET", "/api/collections/api_keys/records", "", 403)

	token := "Bearer " + created.Token
	const namespaces = "/api/collections/namespaces/records"
	service := "/api/collections/services/records/" + svc.Id
	usage := "/api/namespaces/" + namespace + "/usage"
	deploy := "/api/services/" + svc.Id + "/deploy"
	activityCall(t, app, token, "GET", usage, "", 200)
	activityCall(t, app, token, "GET", service, "", 200)
	list = activityCall(t, app, token, "GET", namespaces+"?page=1&perPage=100", "", 200)
	var page struct {
		Items []struct{ ID string }
	}
	if err := json.Unmarshal(list, &page); err != nil || len(page.Items) != 1 || page.Items[0].ID != namespace {
		t.Fatalf("unexpected scoped namespace list: %s", list)
	}
	activityCall(t, app, session, "GET", namespaces+"/"+personal.Id, "", 200)
	activityCall(t, app, token, "GET", namespaces+"/"+personal.Id, "", 404)
	activityCall(t, app, token, "GET", "/api/namespaces/"+personal.Id+"/usage", "", 404)
	activityCall(t, app, token, "GET", namespaces+"?filter=id%21%3D%22%22", "", 400)
	activityCall(t, app, token, "GET", service+"?expand=namespace", "", 400)
	activityCall(t, app, apiKeyPrefix+created.ID+"."+strings.Repeat("0", 64), "GET", usage, "", 401)
	activityCall(t, app, token, "GET", keys, "", 403)
	activityCall(t, app, token, "POST", keys, `{"name":"extra"}`, 403)
	activityCall(t, app, token, "DELETE", keys+"/"+created.ID, "", 403)
	activityCall(t, app, token, "POST", "/api/collections/users/auth-refresh", "", 403)
	activityCall(t, app, token, "PATCH", "/api/collections/users/records/"+user.Id, `{"name":"new"}`, 403)
	activityCall(t, app, token, "POST", "/api/files/token", "", 403)
	activityCall(t, app, token, "POST", "/api/batch", "", 403)
	member.Set("role", "developer")
	if err := app.Save(member); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, token, "POST", deploy, "{}", 403)
	deployKey := decodeAPIKey(t, activityCall(t, app, session, "POST", keys, input("deploy"), 201))
	activityCall(t, app, deployKey.Token, "PATCH", service, `{"stay_current":true}`, 403)
	otherNamespaceKey := decodeAPIKey(t, activityCall(t, app, session, "POST", keys, fmt.Sprintf(`{"name":"other","namespace":%q,"permission":"deploy"}`, personal.Id), 201))
	activityCall(t, app, otherNamespaceKey.Token, "GET", service, "", 404)
	activityCall(t, app, otherNamespaceKey.Token, "POST", deploy, "{}", 404)
	activityCall(t, app, deployKey.Token, "POST", deploy, "{}", 200)
	events, err := app.FindAllRecords("activity_events")
	if err != nil || len(events) != 1 {
		t.Fatalf("expected one namespace event, got %d (%v)", len(events), err)
	}
	event := events[0]
	if event.GetString("action") != "deployment.requested" || event.GetString("actor_kind") != "api_key" || event.GetString("actor_id") != deployKey.ID || event.GetString("actor_label") != "API key (@api-key-user)" {
		t.Fatalf("incorrect key attribution: %s", activityJSON(event))
	}
	if strings.Contains(string(activityJSON(event)), deployKey.Token) {
		t.Fatal("API key leaked into activity")
	}
	member.Set("role", "viewer")
	if err := app.Save(member); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, deployKey.Token, "GET", usage, "", 200)
	activityCall(t, app, deployKey.Token, "POST", deploy, "{}", 404)
	activityCall(t, app, session, "DELETE", keys+"/"+created.ID, "", 204)
	activityCall(t, app, token, "GET", usage, "", 401)
	if err := app.Delete(member); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, deployKey.Token, "GET", usage, "", 404)

	user.Set("approved", false)
	if err := app.Save(user); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, session, "POST", keys, input("read"), 403)
	activityCall(t, app, otherNamespaceKey.Token, "GET", namespaces, "", 401)
	activityCall(t, app, session, "DELETE", keys+"/"+deployKey.ID, "", 204)
}

func TestAPIKeyInvalidatedByPasswordChangeAndAccountDeletion(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "key-owner")
	if err != nil {
		t.Fatal(err)
	}
	session, err := user.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	namespace, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	created := decodeAPIKey(t, activityCall(t, app, session, "POST", "/api/account/keys", fmt.Sprintf(`{"name":"local","namespace":%q,"permission":"read"}`, namespace.Id), 201))
	usage := "/api/namespaces/" + namespace.Id + "/usage"
	activityCall(t, app, created.Token, "GET", usage, "", 200)
	user.SetPassword("a different correct horse")
	if err := app.Save(user); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, created.Token, "GET", usage, "", 401)
	if err := app.Delete(user); err != nil {
		t.Fatal(err)
	}
	if _, err := app.FindRecordById("api_keys", created.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expected API key to be removed with the user, got %v", err)
	}
}
