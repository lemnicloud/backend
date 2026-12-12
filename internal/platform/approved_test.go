package platform

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestUnapprovedUsers(t *testing.T) {
	headers := map[string]string{}
	var svcID, nsID, regionID, pageID string
	factory := func(t testing.TB) *tests.TestApp {
		app := newApp(t)
		svc, _, _ := deployFixture(t, app, 1) // erin's service, in her personal namespace
		svcID, nsID = svc.Id, svc.GetString("namespace")
		region := testRegion(t, app)
		region.Set("pages_domain", "pages.test")
		if err := app.Save(region); err != nil {
			t.Fatal(err)
		}
		setConfig(t, app, "storage.direct_namespaces", []string{nsID})
		regionID = region.Id
		pageID = mustCreate(t, app, "pages", map[string]any{"namespace": nsID, "name": "blog", "region": regionID, "enabled": true}).Id
		erin, _ := app.FindFirstRecordByData("users", "handle", "erin")
		erin.Set("approved", false)
		if err := app.Save(erin); err != nil {
			t.Fatal(err)
		}
		headers["Authorization"] = userToken(t, app, "erin")
		return app
	}
	refused := []string{"Verify your email"}
	scenarios := []tests.ApiScenario{
		{
			Name: "an unapproved user can still read", Method: http.MethodGet, URL: "/api/collections/services/records",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 200, ExpectedContent: []string{`"name":"hello"`},
		},
		{
			Name: "but can't create a namespace", Method: http.MethodPost, URL: "/api/collections/namespaces/records",
			Body: strings.NewReader(`{"slug": "acme", "kind": "shared"}`), Headers: headers, TestAppFactory: factory,
			ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or a network", Method: http.MethodPost, URL: "/api/collections/networks/records",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or a page", Method: http.MethodPost, URL: "/api/collections/pages/records",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or change a page", Method: http.MethodPatch, URL: "/api/collections/pages/records/{page}",
			Body: strings.NewReader(`{"spa": true}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or delete a page", Method: http.MethodDelete, URL: "/api/collections/pages/records/{page}",
			Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or change a service", Method: http.MethodPatch, URL: "/api/collections/services/records/{svc}",
			Body: strings.NewReader(`{"cell_count": 2}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or deploy", Method: http.MethodPost, URL: "/api/services/{svc}/deploy",
			Body: strings.NewReader(`{}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
		{
			Name: "or set environment variables", Method: http.MethodPut, URL: "/api/services/{svc}/env",
			Body: strings.NewReader(`{"vars": []}`), Headers: headers, TestAppFactory: factory, ExpectedStatus: 403, ExpectedContent: refused,
		},
	}
	for _, s := range scenarios {
		// The service's id is only known once the factory has run.
		url, build := s.URL, s.TestAppFactory
		s.TestAppFactory = func(t testing.TB) *tests.TestApp {
			app := build(t)
			s.URL = strings.NewReplacer("{svc}", svcID, "{page}", pageID).Replace(url)
			if strings.HasSuffix(url, "/networks/records") {
				s.Body = strings.NewReader(`{"name": "backend", "ip_range": "10.10.0.0/24", "namespace": "` + nsID + `"}`)
			}
			if strings.HasSuffix(url, "/pages/records") {
				s.Body = strings.NewReader(`{"name": "shop", "region": "` + regionID + `", "namespace": "` + nsID + `"}`)
			}
			return app
		}
		s.Test(t)
	}
}

// Confirming the verification email grants access. Password reset must not, and a later
// confirmation must not turn access back on after an operator disables the account.
func TestEmailVerificationApproves(t *testing.T) {
	app := newApp(t)
	u, err := newUser(t, app, "newbie")
	if err != nil {
		t.Fatal(err)
	}
	u.Set("approved", false)
	u.SetVerified(false)
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	app.TestMailer.Reset()
	reset, err := u.NewPasswordResetToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-password-reset", "", `{"token":"`+reset+`","password":"another horse battery","passwordConfirm":"another horse battery"}`); res.status != 204 {
		t.Fatalf("confirm-password-reset: %d %s", res.status, res.body)
	}
	u, _ = app.FindRecordById("users", u.Id)
	if u.Verified() || u.GetBool("approved") || approvedOrNotUser(u) {
		t.Fatalf("password reset verified=%v approved=%v", u.Verified(), u.GetBool("approved"))
	}

	token, err := u.NewVerificationToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-verification", "", `{"token":"`+token+`"}`); res.status != 204 {
		t.Fatalf("confirm-verification: %d %s", res.status, res.body)
	}
	u, _ = app.FindRecordById("users", u.Id)
	if !u.Verified() || !u.GetBool("approved") || !approvedOrNotUser(u) {
		t.Fatalf("verified=%v approved=%v", u.Verified(), u.GetBool("approved"))
	}

	u.Set("approved", false)
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
	again, err := u.NewVerificationToken()
	if err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/confirm-verification", "", `{"token":"`+again+`"}`); res.status != 204 {
		t.Fatalf("confirm again: %d %s", res.status, res.body)
	}
	u, _ = app.FindRecordById("users", u.Id)
	if !u.Verified() || u.GetBool("approved") || approvedOrNotUser(u) {
		t.Fatalf("disabled account verified=%v approved=%v", u.Verified(), u.GetBool("approved"))
	}
	auth := userToken(t, app, "newbie")
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/namespaces/records", auth, `{"slug":"acme","kind":"shared"}`); res.status != 403 || !strings.Contains(string(res.body), "This account is disabled") {
		t.Fatalf("disabled write: %d %s", res.status, res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", "/api/collections/users/records/"+u.Id, auth, `{"approved":true}`); res.status != 200 {
		t.Fatalf("update: %d %s", res.status, res.body)
	}
	u, _ = app.FindRecordById("users", u.Id)
	if u.GetBool("approved") {
		t.Fatal("a user approved themselves")
	}

	app.TestMailer.Reset()
	if res := jsonRequest(t, srv.URL, "POST", "/api/collections/users/records", "", `{"email":"x@example.com","password":"correct horse battery","passwordConfirm":"correct horse battery","handle":"xavier","name":"X","approved":true}`); res.status != 200 {
		t.Fatalf("sign-up: %d %s", res.status, res.body)
	}
	x, _ := app.FindFirstRecordByData("users", "handle", "xavier")
	if x.GetBool("approved") || x.Verified() {
		t.Fatal("sign-up granted access")
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && app.TestMailer.TotalSend() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if app.TestMailer.TotalSend() != 1 || !strings.Contains(app.TestMailer.LastMessage().HTML, "/app/confirm-verification?token=") {
		t.Fatalf("verification email: %d messages, html %q", app.TestMailer.TotalSend(), app.TestMailer.LastMessage().HTML)
	}
}
