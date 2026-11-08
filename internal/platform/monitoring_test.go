package platform

import (
	"net/http"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestVerifyMonitoringUsesPocketBaseToken(t *testing.T) {
	headers := map[string]string{}
	var remoteUser string
	(&tests.ApiScenario{
		Name:    "a PocketBase user token opens its namespace",
		Method:  http.MethodGet,
		URL:     "/api/monitoring/verify",
		Headers: headers,
		TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			user, err := newUser(t, app, "alice")
			if err != nil {
				t.Fatal(err)
			}
			ns, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
			if err != nil {
				t.Fatal(err)
			}
			headers["Cookie"] = monitoringCookie + "=" + userToken(t, app, "alice") + "; " + monitoringNamespaceCookie + "=" + ns.Id
			remoteUser = grafanaLogin(ns.Id)
			if _, err := app.FindCollectionByNameOrId("monitoring_sessions"); err == nil {
				t.Fatal("monitoring_sessions still exists")
			}
			return app
		},
		ExpectedStatus: http.StatusOK,
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			if got := res.Header.Get("Remote-User"); got != remoteUser {
				t.Errorf("Remote-User = %q, want %q", got, remoteUser)
			}
		},
	}).Test(t)
}

func TestVerifyMonitoringRejectsUnauthorizedNamespace(t *testing.T) {
	headers := map[string]string{}
	(&tests.ApiScenario{
		Name:    "a valid token cannot select somebody else's namespace",
		Method:  http.MethodGet,
		URL:     "/api/monitoring/verify",
		Headers: headers,
		TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			if _, err := newUser(t, app, "alice"); err != nil {
				t.Fatal(err)
			}
			bob, err := newUser(t, app, "bob")
			if err != nil {
				t.Fatal(err)
			}
			bobNS, err := app.FindFirstRecordByData("namespaces", "personal_for", bob.Id)
			if err != nil {
				t.Fatal(err)
			}
			headers["Cookie"] = monitoringCookie + "=" + userToken(t, app, "alice") + "; " + monitoringNamespaceCookie + "=" + bobNS.Id
			return app
		},
		ExpectedStatus:  http.StatusUnauthorized,
		ExpectedContent: []string{"Missing or invalid authentication."},
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			cookies := strings.Join(res.Header.Values("Set-Cookie"), "\n")
			if !strings.Contains(cookies, monitoringCookie+"=") || !strings.Contains(cookies, monitoringNamespaceCookie+"=") {
				t.Errorf("denial did not clear both monitoring cookies: %s", cookies)
			}
		},
	}).Test(t)
}

func TestUserTimezone(t *testing.T) {
	for value, want := range map[string]string{"": "utc", "UTC": "utc", "Asia/Jakarta": "Asia/Jakarta"} {
		if got := grafanaTimezone(value); got != want {
			t.Errorf("grafanaTimezone(%q) = %q, want %q", value, got, want)
		}
		if !validTimezone(value) {
			t.Errorf("%q refused", value)
		}
	}
	for _, value := range []string{"Local", "Mars/Olympus", "../../etc/passwd", "Asia/Jakarta&from=now-1y"} {
		if validTimezone(value) {
			t.Errorf("%q accepted", value)
		}
	}
	app := newApp(t)
	u, err := newUser(t, app, "tzuser")
	if err != nil {
		t.Fatal(err)
	}
	u.Set("timezone", "Mars/Olympus")
	if err := app.Save(u); err == nil {
		t.Fatal("saved an unknown time zone")
	}
	u.Set("timezone", "Asia/Jakarta")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
}
