package platform

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"strings"
	"testing"
)

func TestSuperadminNamespaceAccess(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	operator, err := newUser(t, app, "operator")
	if err != nil {
		t.Fatal(err)
	}
	operator.Set("superadmin", true)
	if err := app.Save(operator); err != nil {
		t.Fatal(err)
	}
	outsider, err := newUser(t, app, "outsider")
	if err != nil {
		t.Fatal(err)
	}
	nsID := svc.GetString("namespace")
	shared := mustCreate(t, app, "namespaces", map[string]any{"slug": "team", "kind": "shared"})
	owner, _ := app.FindFirstRecordByData("users", "handle", "erin")
	member := mustCreate(t, app, "namespace_members", map[string]any{"namespace": shared.Id, "user": owner.Id, "role": "owner"})
	system := mustCreate(t, app, "namespaces", map[string]any{"slug": "platform", "kind": "system"})
	srv := serveApp(t, app)
	token := userToken(t, app, "operator")
	request := func(method, path, body string, status int) {
		t.Helper()
		res := jsonRequest(t, srv.URL, method, path, token, body)
		if res.status != status {
			t.Fatalf("%s %s: %d %s, want %d", method, path, res.status, res.body, status)
		}
	}
	for _, id := range []string{nsID, shared.Id, system.Id} {
		request("GET", "/api/collections/namespaces/records/"+id, "", 200)
		request("GET", "/api/namespaces/"+id+"/members", "", 200)
	}
	res := jsonRequest(t, srv.URL, "GET", "/api/collections/namespaces/records", token, "")
	for _, id := range []string{nsID, shared.Id, system.Id} {
		if !strings.Contains(string(res.body), id) {
			t.Fatalf("namespace missing from list: %s", res.body)
		}
	}
	request("GET", "/api/collections/services/records/"+svc.Id, "", 200)
	request("PATCH", "/api/collections/services/records/"+svc.Id, `{"ref":"main"}`, 200)
	request("GET", "/api/services/"+svc.Id+"/env", "", 200)
	request("PUT", "/api/services/"+svc.Id+"/env", `{"vars":[]}`, 200)
	request("GET", "/api/namespaces/"+nsID+"/secrets", "", 200)
	request("GET", "/api/namespaces/"+nsID+"/scheduled-jobs", "", 200)
	request("POST", "/api/namespaces/"+shared.Id+"/members", `{"handle":"outsider","role":"owner"}`, 201)
	request("DELETE", "/api/collections/namespace_members/records/"+member.Id, "", 204)
	other, _ := app.FindFirstRecordByFilter("namespace_members", "namespace = {:ns} && user = {:user}", dbx.Params{"ns": shared.Id, "user": outsider.Id})
	request("DELETE", "/api/collections/namespace_members/records/"+other.Id, "", 400)
	request("POST", "/api/namespaces/"+nsID+"/members", `{"handle":"outsider","role":"owner"}`, 400)
	request("PATCH", "/api/collections/namespaces/records/"+shared.Id, `{"kind":"system"}`, 404)
	if n, err := app.CountRecords("namespace_members", dbx.HashExp{"namespace": nsID, "user": operator.Id}); err != nil || n != 0 {
		t.Fatalf("superadmin membership: %d %v", n, err)
	}
	request("DELETE", "/api/collections/namespaces/records/"+shared.Id, "", 204)
	operator.Set("approved", false)
	if err := app.Save(operator); err != nil {
		t.Fatal(err)
	}
	request("GET", "/api/services/"+svc.Id+"/env", "", 200)
	request("PUT", "/api/services/"+svc.Id+"/env", `{"vars":[]}`, 403)
	request("PATCH", "/api/collections/services/records/"+svc.Id, `{"ref":"main"}`, 403)
	operator.Set("superadmin", false)
	if err := app.Save(operator); err != nil {
		t.Fatal(err)
	}
	request("GET", "/api/collections/services/records/"+svc.Id, "", 404)
	request("GET", "/api/services/"+svc.Id+"/env", "", 404)
}

func TestSuperadminGrantIsOperatorManaged(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "ordinary")
	if err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "ordinary")
	path := "/api/collections/users/records/" + user.Id
	res := jsonRequest(t, srv.URL, "PATCH", path, token, `{"superadmin":true}`)
	if res.status != 200 {
		t.Fatalf("update: %d %s", res.status, res.body)
	}
	user, _ = app.FindRecordById("users", user.Id)
	if user.GetBool("superadmin") {
		t.Fatal("user promoted themselves")
	}
	res = jsonRequest(t, srv.URL, "POST", "/api/collections/users/records", "", `{"email":"signup@example.com","password":"correct horse battery","passwordConfirm":"correct horse battery","handle":"signup","name":"Signup","superadmin":true}`)
	if res.status != 200 {
		t.Fatalf("signup: %d %s", res.status, res.body)
	}
	signup, _ := app.FindFirstRecordByData("users", "handle", "signup")
	if signup.GetBool("superadmin") {
		t.Fatal("signup granted superadmin")
	}
	res = jsonRequest(t, srv.URL, "PATCH", path, superuserToken(t, app), `{"superadmin":true}`)
	if res.status != 200 {
		t.Fatalf("operator grant: %d %s", res.status, res.body)
	}
	res = jsonRequest(t, srv.URL, "PATCH", path, token, `{"name":"Updated","superadmin":false}`)
	if res.status != 200 {
		t.Fatalf("profile update: %d %s", res.status, res.body)
	}
	user, _ = app.FindRecordById("users", user.Id)
	if !user.GetBool("superadmin") {
		t.Fatal("profile update lost operator grant")
	}
}
