package platform

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestAPIKeyResourceWritesStayInNamespace(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	namespace := svc.GetString("namespace")
	owner, err := newUser(t, app, "resource-key-owner")
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.FindFirstRecordByData("namespaces", "personal_for", owner.Id)
	if err != nil {
		t.Fatal(err)
	}
	member := mustCreate(t, app, "namespace_members", map[string]any{"namespace": namespace, "user": owner.Id, "role": "viewer"})
	session, err := owner.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	issue := func(permission string, status int) []byte {
		t.Helper()
		return activityCall(t, app, session, "POST", "/api/account/keys", fmt.Sprintf(`{"name":"ci","namespace":%q,"permission":%q}`, namespace, permission), status)
	}
	issue("write", 403)
	member.Set("role", "developer")
	if err := app.Save(member); err != nil {
		t.Fatal(err)
	}
	writeKey := decodeAPIKey(t, issue("write", 201))
	deployKey := decodeAPIKey(t, issue("deploy", 201))
	if writeKey.Permission != "write" {
		t.Fatalf("unexpected permission %q", writeKey.Permission)
	}

	const networks = "/api/collections/networks/records"
	networkBody := func(ns string) string {
		return fmt.Sprintf(`{"namespace":%q,"name":"automation","ip_range":"10.51.0.0/24"}`, ns)
	}
	activityCall(t, app, deployKey.Token, "POST", networks, networkBody(namespace), 403)
	activityCall(t, app, writeKey.Token, "POST", networks, networkBody(other.Id), 404)
	activityCall(t, app, writeKey.Token, "POST", networks+"?expand=namespace", networkBody(namespace), 400)
	raw := activityCall(t, app, writeKey.Token, "POST", networks, networkBody(namespace), 200)
	var network struct{ ID string }
	if err := json.Unmarshal(raw, &network); err != nil || network.ID == "" {
		t.Fatalf("invalid created network: %s (%v)", raw, err)
	}
	activityCall(t, app, writeKey.Token, "GET", networks+"/"+network.ID, "", 200)
	activityCall(t, app, deployKey.Token, "GET", networks, "", 403)
	activityCall(t, app, writeKey.Token, "PATCH", networks+"/"+network.ID, `{"vxlan_id":123}`, 403)
	activityCall(t, app, writeKey.Token, "DELETE", networks+"/"+network.ID, "", 403)
	activityCall(t, app, writeKey.Token, "POST", "/api/collections/namespaces/records", `{"kind":"shared","slug":"another"}`, 403)
	activityCall(t, app, writeKey.Token, "POST", "/api/account/keys", "{}", 403)

	service := "/api/collections/services/records/" + svc.Id
	activityCall(t, app, writeKey.Token, "PATCH", service, fmt.Sprintf(`{"namespace":%q}`, other.Id), 404)
	activityCall(t, app, writeKey.Token, "PATCH", service, fmt.Sprintf(`{"network":%q}`, network.ID), 200)
	activityCall(t, app, writeKey.Token, "PATCH", service, `{"git_generation":123}`, 400)
	var upload bytes.Buffer
	form := multipart.NewWriter(&upload)
	part, err := form.CreateFormFile("favicon", "favicon.png")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write([]byte("\x89PNG\r\n\x1a\n"))
	_ = form.Close()
	(&tests.ApiScenario{Name: "multipart favicon", Method: "PATCH", URL: service, Body: &upload, Headers: map[string]string{"Authorization": writeKey.Token, "Content-Type": form.FormDataContentType()}, ExpectedStatus: 400, ExpectedContent: []string{"favicon"}, TestAppFactory: func(testing.TB) *tests.TestApp { return app }, DisableTestAppCleanup: true}).Test(t)
	current, err := app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	if current.GetString("network") != network.ID || current.GetString("namespace") != namespace {
		t.Fatalf("unexpected service attachment: %q in %q", current.GetString("network"), current.GetString("namespace"))
	}

	activityCall(t, app, writeKey.Token, "POST", "/api/namespaces/"+other.Id+"/secrets", `{"kind":"git_https","name":"other","username":"example","password":"fixture"}`, 404)
	activityCall(t, app, writeKey.Token, "POST", "/api/services/"+svc.Id+"/domains", `{"hostname":"project.example.com"}`, 404)
	event, err := app.FindFirstRecordByData("activity_events", "action", "network.created")
	if err != nil {
		t.Fatal(err)
	}
	if event.GetString("actor_kind") != "api_key" || event.GetString("actor_id") != writeKey.ID || event.GetString("namespace") != namespace {
		t.Fatalf("unexpected activity attribution for %q", event.Id)
	}
	if foreign, err := app.FindAllRecords("activity_events"); err != nil {
		t.Fatal(err)
	} else {
		for _, event := range foreign {
			if event.GetString("namespace") == other.Id {
				t.Fatal("the API key generated activity in another namespace")
			}
		}
	}

	// Only a delete key removes resources, and no key reaches the volume file explorer.
	deleteKey := decodeAPIKey(t, issue("delete", 201))
	if deleteKey.Permission != "delete" {
		t.Fatalf("unexpected permission %q", deleteKey.Permission)
	}
	activityCall(t, app, deleteKey.Token, "PATCH", service, `{"network":""}`, 200)
	activityCall(t, app, writeKey.Token, "DELETE", networks+"/"+network.ID, "", 403)
	activityCall(t, app, deleteKey.Token, "DELETE", networks+"/"+network.ID+"?expand=namespace", "", 400)
	activityCall(t, app, deleteKey.Token, "DELETE", "/api/collections/namespaces/records/"+namespace, "", 403)
	activityCall(t, app, deleteKey.Token, "DELETE", "/api/collections/networks/records/"+network.ID, "", 204)
	if _, err := app.FindRecordById("networks", network.ID); err == nil {
		t.Fatal("the delete key did not remove the network")
	}
	deleted, err := app.FindFirstRecordByData("activity_events", "action", "network.deleted")
	if err != nil || deleted.GetString("actor_kind") != "api_key" || deleted.GetString("actor_id") != deleteKey.ID {
		t.Fatalf("network deletion was not attributed to the key (%v)", err)
	}
	// Refused before any lookup, so the key learns nothing about the volume.
	files := "/api/volumes/volume000000001/files"
	for _, key := range []string{writeKey.Token, deleteKey.Token} {
		activityCall(t, app, key, "POST", files, `{"op":"list","path":"/"}`, 403)
		activityCall(t, app, key, "PUT", files+"/upload", "", 403)
		activityCall(t, app, key, "POST", files+"/download", `{"path":"/"}`, 403)
		activityCall(t, app, key, "POST", files+"/uploads", `{}`, 403)
		activityCall(t, app, key, "DELETE", files+"/uploads/upload000000001", "", 403)
	}

	member.Set("role", "viewer")
	if err := app.Save(member); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, writeKey.Token, "POST", networks, networkBody(namespace), 403)
	activityCall(t, app, deleteKey.Token, "DELETE", service, "", 403)
	activityCall(t, app, writeKey.Token, "GET", "/api/collections/services/records/"+svc.Id, "", 200)
}
