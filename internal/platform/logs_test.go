package platform

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestVictoriaLogsURLValidation(t *testing.T) {
	app := newApp(t)
	for _, fields := range []map[string]any{
		{"key": logsVictoriaURLKey, "scope": "runner:abc", "value": "http://127.0.0.1:9428"},
		{"key": logsVictoriaURLKey, "scope": "global", "value": "udp://127.0.0.1:1514"},
		{"key": logsVictoriaURLKey, "scope": "global", "value": "http://127.0.0.1:9428?token=x"},
	} {
		if _, err := create(t, app, "platform_config", fields); err == nil {
			t.Fatalf("accepted invalid logging config: %+v", fields)
		}
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": "http://127.0.0.1:9428"}); err != nil {
		t.Fatalf("valid logging config rejected: %v", err)
	}
}

func TestLogAccountIsAssignedOnce(t *testing.T) {
	app := newApp(t)
	erin, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ada, err := newUser(t, app, "ada")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := app.FindFirstRecordByData("namespaces", "personal_for", erin.Id)
	second, _ := app.FindFirstRecordByData("namespaces", "personal_for", ada.Id)
	if first.GetInt("logs_account_id") < 1 || second.GetInt("logs_account_id") < 1 || first.GetInt("logs_account_id") == second.GetInt("logs_account_id") {
		t.Fatalf("accounts %d and %d", first.GetInt("logs_account_id"), second.GetInt("logs_account_id"))
	}
	kept := first.GetInt("logs_account_id")
	scenario := tests.ApiScenario{
		Name: "an API update cannot change the log account", Method: http.MethodPatch,
		URL: "/api/collections/namespaces/records/" + first.Id, Body: strings.NewReader(`{"display_name":"renamed","logs_account_id":999}`),
		Headers: map[string]string{"Authorization": superuserToken(t, app)}, ExpectedStatus: http.StatusOK,
		ExpectedContent:       []string{`"display_name":"renamed"`, `"logs_account_id":` + strconv.Itoa(kept)},
		DisableTestAppCleanup: true, TestAppFactory: func(testing.TB) *tests.TestApp { return app },
	}
	scenario.Test(t)
	first, _ = app.FindRecordById("namespaces", first.Id)
	if first.GetInt("logs_account_id") != kept || first.GetString("display_name") != "renamed" {
		t.Fatalf("account=%d name=%q", first.GetInt("logs_account_id"), first.GetString("display_name"))
	}
}

func TestReleaseBuildLogReadsTheNamespaceTenant(t *testing.T) {
	var gotAccount, gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAccount = r.Header.Get("AccountID")
		if r.Header.Get("ProjectID") != "0" {
			t.Errorf("ProjectID = %q", r.Header.Get("ProjectID"))
		}
		body, _ := io.ReadAll(r.Body)
		values, _ := url.ParseQuery(string(body))
		gotQuery = values.Get("query")
		fmt.Fprintln(w, `{"_time":"2026-11-04T00:00:02Z","_msg":"second"}`)
		fmt.Fprintln(w, `{"_time":"2026-11-04T00:00:01Z","_msg":"first"}`)
	}))
	defer srv.Close()

	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if _, err := create(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": srv.URL}); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	(&tests.ApiScenario{
		Name: "read a release build log", Method: http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/releases/" + rel.Id + "/build-log",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		ExpectedStatus:        http.StatusOK,
		ExpectedContent:       []string{`"log":"first\nsecond"`},
		DisableTestAppCleanup: true, TestAppFactory: func(testing.TB) *tests.TestApp { return app },
	}).Test(t)
	if gotAccount != strconv.Itoa(ns.GetInt("logs_account_id")) || !strings.Contains(gotQuery, `release_id:="`+rel.Id+`"`) || !strings.Contains(gotQuery, `source:="build"`) {
		t.Fatalf("account=%s query=%s", gotAccount, gotQuery)
	}
}
