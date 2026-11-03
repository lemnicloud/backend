package platform

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/tests"
)

func TestVictoriaLogQueryIsEscapedAndServiceScoped(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	var mu sync.Mutex
	var gotQuery, gotFilter, gotStart, gotLimit, gotAccount, gotProject string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotQuery = r.URL.Query().Get("query")
		gotFilter = r.URL.Query().Get("extra_stream_filters")
		gotStart = r.URL.Query().Get("start")
		gotLimit = r.URL.Query().Get("limit")
		gotAccount = r.Header.Get("AccountID")
		gotProject = r.Header.Get("ProjectID")
		mu.Unlock()
		io.WriteString(w, `{"_time":"2026-11-03T10:00:01.5Z","_msg":"second","log_id":"two","level":"error","release_id":"r2","cell_id":"c2","stream":"combined","truncated":true}`+"\n")
		io.WriteString(w, `{"_time":"2026-11-03T10:00:01Z","_msg":"first","log_id":"one","level":"info","release_id":"r1","cell_id":"c1","stream":"combined"}`+"\n")
	}))
	defer server.Close()
	mustCreate(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": server.URL})

	scenario := tests.ApiScenario{
		Name:                  "reader gets normalized service logs",
		Method:                http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/logs?range=1h&limit=25&q=a.*(b)",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		ExpectedStatus:        http.StatusOK,
		ExpectedContent:       []string{`"id":"one"`, `"message":"first"`, `"id":"two"`, `"truncated":true`},
		DisableTestAppCleanup: true,
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			if res.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("Cache-Control = %q", res.Header.Get("Cache-Control"))
			}
			var body struct {
				Items []serviceLog `json:"items"`
			}
			if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if len(body.Items) != 2 || body.Items[0].ID != "one" || body.Items[1].ID != "two" {
				t.Fatalf("logs are not oldest-to-newest: %+v", body.Items)
			}
			if body.Items[0].Time != "2026-11-03T10:00:01.000000000Z" || body.Items[1].Time != "2026-11-03T10:00:01.500000000Z" {
				t.Fatalf("times are not fixed-width: %q %q", body.Items[0].Time, body.Items[1].Time)
			}
		},
	}
	scenario.Test(t)
	info := tests.ApiScenario{
		Name: "platform info advertises logs without exposing the endpoint", Method: http.MethodGet, URL: "/api/platform/info",
		Headers: map[string]string{"Authorization": userToken(t, app, "erin")}, ExpectedStatus: http.StatusOK,
		ExpectedContent: []string{`"logs_available":true`}, NotExpectedContent: []string{server.URL},
		DisableTestAppCleanup: true, TestAppFactory: func(testing.TB) *tests.TestApp { return app },
	}
	info.Test(t)
	mu.Lock()
	defer mu.Unlock()
	if gotQuery != `_msg:~"(?i)a\\.\\*\\(b\\)"` {
		t.Errorf("query = %q", gotQuery)
	}
	if gotFilter != `{"service_id":"`+svc.Id+`"}` {
		t.Errorf("extra_stream_filters = %q", gotFilter)
	}
	if gotStart != "-1h" || gotLimit != "25" {
		t.Errorf("start=%q limit=%q", gotStart, gotLimit)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	if gotAccount != strconv.Itoa(ns.GetInt("logs_account_id")) || gotProject != "0" || ns.GetInt("logs_account_id") < 1 {
		t.Errorf("tenant AccountID=%q ProjectID=%q namespace=%d", gotAccount, gotProject, ns.GetInt("logs_account_id"))
	}
}

func TestServiceLogsConcealAndValidate(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	if _, err := newUser(t, app, "outsider"); err != nil {
		t.Fatal(err)
	}
	ownerHeaders := map[string]string{"Authorization": userToken(t, app, "erin")}
	outsiderHeaders := map[string]string{"Authorization": userToken(t, app, "outsider")}
	factory := func(testing.TB) *tests.TestApp { return app }
	for _, scenario := range []tests.ApiScenario{
		{Name: "logging is not configured", Method: http.MethodGet, URL: "/api/services/" + svc.Id + "/logs", Headers: ownerHeaders, ExpectedStatus: http.StatusNotFound, ExpectedContent: []string{`"status":404`}},
		{Name: "nonmember is concealed", Method: http.MethodGet, URL: "/api/services/" + svc.Id + "/logs", Headers: outsiderHeaders, ExpectedStatus: http.StatusNotFound, ExpectedContent: []string{`"status":404`}},
	} {
		scenario.DisableTestAppCleanup = true
		scenario.TestAppFactory = factory
		scenario.Test(t)
	}

	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer server.Close()
	mustCreate(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": server.URL})
	for _, rawURL := range []string{
		"/api/services/" + svc.Id + "/logs?range=2h",
		"/api/services/" + svc.Id + "/logs?limit=0",
		"/api/services/" + svc.Id + "/logs?q=" + strings.Repeat("x", 257),
	} {
		scenario := tests.ApiScenario{Name: "invalid log input", Method: http.MethodGet, URL: rawURL, Headers: ownerHeaders, ExpectedStatus: http.StatusBadRequest, ExpectedContent: []string{`"status":400`}, DisableTestAppCleanup: true, TestAppFactory: factory}
		scenario.Test(t)
	}
}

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

func TestServiceLogsUnavailable(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	defer server.Close()
	mustCreate(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": server.URL})
	scenario := tests.ApiScenario{
		Name: "VictoriaLogs outage is reported", Method: http.MethodGet, URL: "/api/services/" + svc.Id + "/logs",
		Headers: map[string]string{"Authorization": userToken(t, app, "erin")}, ExpectedStatus: http.StatusServiceUnavailable,
		ExpectedContent: []string{`"status":503`}, DisableTestAppCleanup: true,
		TestAppFactory: func(testing.TB) *tests.TestApp { return app },
	}
	scenario.Test(t)
}

func TestServiceLogTailForwardsSSEAndCancelsUpstream(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	canceled := make(chan struct{})
	var gotFilter, gotOffset, gotAccount string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFilter = r.URL.Query().Get("extra_stream_filters")
		gotOffset = r.URL.Query().Get("start_offset")
		gotAccount = r.Header.Get("AccountID")
		io.WriteString(w, `{"_time":"2026-11-03T10:00:00Z","_msg":"live","log_id":"live-1","level":"info","release_id":"r1","cell_id":"c1","stream":"combined"}`+"\n")
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	mustCreate(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": server.URL})

	scenario := tests.ApiScenario{
		Name:                  "tail is normalized as SSE",
		Method:                http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/logs/tail?q=live",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		ExpectedStatus:        http.StatusOK,
		ExpectedContent:       []string{`data: {"id":"live-1"`, `"message":"live"`},
		Timeout:               100 * time.Millisecond,
		DisableTestAppCleanup: true,
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
	}
	scenario.Test(t)
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("VictoriaLogs request was not canceled with the client request")
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	if gotFilter != `{"service_id":"`+svc.Id+`"}` || gotOffset != "10s" || gotAccount != strconv.Itoa(ns.GetInt("logs_account_id")) {
		t.Fatalf("tail filter=%q offset=%q account=%q", gotFilter, gotOffset, gotAccount)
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
		ExpectedContent: []string{`"display_name":"renamed"`, `"logs_account_id":` + strconv.Itoa(kept)},
		DisableTestAppCleanup: true, TestAppFactory: func(testing.TB) *tests.TestApp { return app },
	}
	scenario.Test(t)
	first, _ = app.FindRecordById("namespaces", first.Id)
	if first.GetInt("logs_account_id") != kept || first.GetString("display_name") != "renamed" {
		t.Fatalf("account=%d name=%q", first.GetInt("logs_account_id"), first.GetString("display_name"))
	}
}

func TestServiceLogTailOpensBeforeFirstLine(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	// Like VictoriaLogs for a quiet service: no response at all until a line arrives.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer server.Close()
	mustCreate(t, app, "platform_config", map[string]any{"key": logsVictoriaURLKey, "scope": "global", "value": server.URL})

	scenario := tests.ApiScenario{
		Name:                  "a quiet tail still opens the stream",
		Method:                http.MethodGet,
		URL:                   "/api/services/" + svc.Id + "/logs/tail",
		Headers:               map[string]string{"Authorization": userToken(t, app, "erin")},
		ExpectedStatus:        http.StatusOK,
		Timeout:               100 * time.Millisecond,
		DisableTestAppCleanup: true,
		TestAppFactory:        func(testing.TB) *tests.TestApp { return app },
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			if got := res.Header.Get("Content-Type"); got != "text/event-stream" {
				t.Fatalf("Content-Type = %q", got)
			}
		},
	}
	scenario.Test(t)
}
