package platform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestServiceObservabilityReadKey(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	read := issueKey(t, app, userToken(t, app, "erin"), ns.Id, levelRead)
	user, err := newUser(t, app, "observability-outsider")
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	outsider := issueKey(t, app, userToken(t, app, "observability-outsider"), other.Id, levelRead)
	from := time.Now().UTC().Truncate(time.Minute).Add(-10 * time.Minute)
	until := from.Add(3 * time.Minute)
	ts := from.Add(time.Minute)
	var calls atomic.Int32
	var mode atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			w.WriteHeader(400)
			return
		}
		q := r.Form.Get("query")
		if !strings.Contains(q, strconv.Quote(svc.Id)) {
			t.Errorf("unscoped query %q", q)
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/api/v1/query_range":
			if q2 := r.Form["extra_label"]; strings.Join(q2, ",") != "namespace_id="+ns.Id+",service_id="+svc.Id || !strings.Contains(q, strconv.Quote(ns.Id)) {
				t.Errorf("unscoped VictoriaMetrics query: %v %s", q2, q)
			}
			if mode.Load() == 1 {
				w.WriteHeader(503)
				return
			}
			fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"cell_id":"cell-example"},"values":[[%d,"0"],[%d,"NaN"],[%d,"14"]]}]}}`, ts.Unix(), ts.Add(30*time.Second).Unix(), ts.Add(time.Minute).Unix())
		case "/select/logsql/query", "/select/logsql/hits":
			if r.Header.Get("AccountID") != strconv.Itoa(ns.GetInt("logs_account_id")) || r.Header.Get("ProjectID") != "0" {
				t.Error("unscoped VictoriaLogs request")
			}
			if r.URL.Path == "/select/logsql/hits" {
				fmt.Fprintf(w, `{"hits":[{"fields":{},"timestamps":[%q],"values":[3],"total":3}]}`, ts.Format(time.RFC3339))
			} else if strings.Contains(q, `source:in("app")`) {
				fmt.Fprintf(w, `{"_time":%q,"source":"app","_msg":"reset while handling request","cell_id":"cell-example"}`+"\n", ts.Format(time.RFC3339))
			} else {
				for i := 0; i < 2; i++ {
					fmt.Fprintf(w, `{"_time":%q,"source":"http","status":"502","request.method":"GET","request.uri":"/checkout?token=never-return","_msg":"raw-http-secret","request.headers.authorization":"hidden"}`+"\n", ts.Add(-time.Duration(i)*time.Second).Format(time.RFC3339))
				}
			}
		default:
			t.Errorf("unexpected upstream request: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(upstream.Close)
	setConfig(t, app, "monitoring.datasource_url", upstream.URL)
	setConfig(t, app, logsVictoriaURLKey, upstream.URL)
	path := "/api/namespaces/" + ns.Id + "/services/" + url.PathEscape(svc.GetString("name"))
	window := "from=" + url.QueryEscape(from.Format(time.RFC3339)) + "&to=" + url.QueryEscape(until.Format(time.RFC3339))
	run := func(name, token, route string, status int, content, notContent []string) {
		t.Helper()
		(&tests.ApiScenario{Name: name, Method: http.MethodGet, URL: route, Headers: map[string]string{"Authorization": token},
			ExpectedStatus: status, ExpectedContent: content, NotExpectedContent: notContent, DisableTestAppCleanup: true,
			TestAppFactory: func(testing.TB) *tests.TestApp { return app },
		}).Test(t)
	}
	run("foreign key cannot use the namespace route", outsider.Token, path+"/observe?"+window, 404, []string{`"status":404`}, nil)
	run("foreign namespace cannot resolve service by ID", outsider.Token, "/api/namespaces/"+other.Id+"/services/"+svc.Id+"/metrics?"+window, 404, []string{`"status":404`}, nil)
	run("refuse unrecognized tenant override", read.Token, path+"/logs?"+window+"&account_id=0", 400, []string{`"status":400`}, nil)
	run("refuse incompatible sources", read.Token, path+"/logs?"+window+"&source=app&status=5xx", 400, []string{`"status":400`}, nil)
	if calls.Load() != 0 {
		t.Fatal("unauthorized or invalid requests reached telemetry")
	}
	secret := []string{"never-return", "raw-http-secret", "request.headers"}
	run("observe by service name", read.Token, path+"/observe?"+window, 200, []string{`"service_id":"` + svc.Id + `"`, `"total":3`, `"status":502`, `"path":"/checkout"`, `"message":"reset while handling request"`, `"deployments":[`}, secret)
	run("metrics supports per-cell and preserves zero", read.Token, path+"/metrics?"+window+"&metrics=cpu&group_by=cell&step=30s", 200,
		[]string{`"step_seconds":30`, `"cell_id":"cell-example"`, `"sample_count":2`, `"min":0`, `"max":14`, `"missing_points":4`, `"value":0`}, []string{"NaN"})
	run("HTTP log counts", read.Token, path+"/logs?"+window+"&status=502&view=counts", 200, []string{`"source":"http"`, `"count":3`, `"peak":{`}, secret)
	run("bounded HTTP entries", read.Token, path+"/logs?"+window+"&status=5xx&limit=1", 200, []string{`"next_cursor":"`, `"truncated":true`}, secret)
	mode.Store(1)
	run("observe retains logs during metrics failure", read.Token, path+"/observe?"+window, 200, []string{`"metrics":{"status":"unavailable"}`, `"total":3`}, secret)
	run("metrics drill-down reports upstream failure", read.Token, path+"/metrics?"+window, 502, []string{`"code":"unavailable"`}, nil)
}
func TestObservationWindowAndLogFilters(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 30, 30, 0, time.UTC)
	w, err := obsParseWindow(url.Values{}, now)
	if err != nil || w.To != now || w.To.Sub(w.From) != 30*time.Minute {
		t.Fatalf("default window: %+v %v", w, err)
	}
	if _, err := obsParseWindow(url.Values{"since": {"25h"}}, now); err == nil {
		t.Fatal("accepted oversized window")
	}
	if _, err := obsStep("30s", obsWindow{now.Add(-24 * time.Hour), now}); err == nil {
		t.Fatal("accepted an excessive point count")
	}
	if step, err := obsStep("auto", obsWindow{now.Add(-24 * time.Hour), now}); err != nil || step != 10*time.Minute {
		t.Fatalf("step: %v %v", step, err)
	}
	if opts, err := obsLogParams(url.Values{}); err != nil || opts.Limit != obsLogDefaultLimit {
		t.Fatalf("default logs limit: %+v %v", opts, err)
	}
	if _, err := obsLogParams(url.Values{"limit": {strconv.Itoa(obsLogMaxLimit + 1)}}); err == nil {
		t.Fatal("accepted oversized limit")
	}
	if opts, err := obsLogParams(url.Values{"limit": {"1"}}); err != nil || opts.Limit != 1 {
		t.Fatalf("custom logs limit: %+v %v", opts, err)
	}
	opts, err := obsLogParams(url.Values{"contains": {`x)" OR service_id:="else`}})
	if err != nil {
		t.Fatal(err)
	}
	q := obsLogQuery(obsSource{obsScope: obsScope{ServiceID: "real"}}, opts)
	if !strings.HasPrefix(q, `service_id:="real" source:in("app","http")`) ||
		!strings.Contains(q, `_msg:*`+logsqlQuote(opts.Contains)+`*`) {
		t.Fatalf("search text was not quoted: %s", q)
	}
	var value structPair
	if err := json.Unmarshal([]byte(`[1,"NaN"]`), &value); err != nil || value.Valid {
		t.Fatalf("missing value not preserved: %+v %v", value, err)
	}
}
