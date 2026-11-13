package platform

import (
	"encoding/json"
	"errors"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func activityCall(t *testing.T, app *tests.TestApp, token, method, path, body string, status int) []byte {
	t.Helper()
	var content []byte
	(&tests.ApiScenario{Name: method + " " + path, Method: method, URL: path, Body: strings.NewReader(body), Headers: map[string]string{"Authorization": token, "Content-Type": "application/json"}, ExpectedStatus: status, NotExpectedContent: []string{"__activity_test_unexpected__"}, TestAppFactory: func(testing.TB) *tests.TestApp { return app }, DisableTestAppCleanup: true, AfterTestFunc: func(t testing.TB, app *tests.TestApp, res *http.Response) {
		var data json.RawMessage
		_ = json.NewDecoder(res.Body).Decode(&data)
		content = data
	}}).Test(t)
	return content
}
func TestActivityAPIIsolationRedactionAndDeletion(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	token, _ := user.NewAuthToken()
	rows, _ := app.FindAllRecords("activity_events")
	if len(rows) != 0 {
		t.Fatal("background fixture saves entered feed")
	}
	path := "/api/namespaces/" + ns.Id + "/secrets"
	raw := activityCall(t, app, token, "POST", path, `{"kind":"git_https","name":"Deploy token","password":"secret_canary_123"}`, 200)
	var secret map[string]any
	_ = json.Unmarshal(raw, &secret)
	activityCall(t, app, token, "PATCH", path+"/"+secret["id"].(string), `{"name":"Deploy token"}`, 200)
	rows, err := app.FindAllRecords("activity_events")
	if err != nil || len(rows) != 1 {
		t.Fatalf("events=%d err=%v", len(rows), err)
	}
	event := rows[0]
	if event.GetString("actor_id") != user.Id || event.GetString("action") != "secret.created" || event.GetString("resource_id") != secret["id"] {
		t.Fatalf("wrong event: %s", activityJSON(event))
	}
	feed := activityCall(t, app, token, "GET", "/api/namespaces/"+ns.Id+"/activity", "", 200)
	if strings.Contains(string(feed), "secret_canary") || strings.Contains(string(feed), "password_sealed") {
		t.Fatal("secret leaked")
	}
	activityCall(t, app, token, "GET", path, "", 200)
	activityCall(t, app, token, "POST", "/api/namespaces/"+ns.Id+"/scheduled-jobs/preview", `{"expression":"0 0 * * *"}`, 200)
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 1 {
		t.Fatal("read-only operation was recorded")
	}
	stranger, _ := newUser(t, app, "audit-stranger")
	otherToken, _ := stranger.NewAuthToken()
	activityCall(t, app, otherToken, "GET", "/api/namespaces/"+ns.Id+"/activity", "", 404)
	activityCall(t, app, otherToken, "POST", path, `{"kind":"git_https","name":"No","password":"attempt_canary"}`, 404)
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 1 {
		t.Fatal("unauthorized probe entered tenant feed")
	}
	activityCall(t, app, token, "DELETE", path+"/"+secret["id"].(string), "", 204)
	rows, _ = app.FindRecordsByFilter("activity_events", "action = 'secret.deleted'", "", 0, 0)
	if len(rows) != 1 || rows[0].GetString("resource_name") != "Deploy token" {
		t.Fatal("deleted resource label lost")
	}
	activityCall(t, app, token, "POST", "/api/collections/activity_events/records", `{"namespace":"`+ns.Id+`","action":"forged"}`, 403)
}
func TestActivityTransactionalRollbackAndNoop(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	token, _ := user.NewAuthToken()
	path := "/api/collections/services/records/" + svc.Id
	before := svc.GetBool("stay_current")
	activityCall(t, app, token, "PATCH", path, `{"stay_current":`+map[bool]string{true: "true", false: "false"}[before]+`}`, 200)
	rows, _ := app.FindAllRecords("activity_events")
	if len(rows) != 0 {
		t.Fatalf("no-op emitted %d events", len(rows))
	}
	app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("result") != "failed" {
			return errors.New("event write unavailable")
		}
		return e.Next()
	})
	activityCall(t, app, token, "PATCH", path, `{"stay_current":`+map[bool]string{true: "false", false: "true"}[before]+`}`, 500)
	stored, _ := app.FindRecordById("services", svc.Id)
	if stored.GetBool("stay_current") != before {
		t.Fatal("mutation survived failed activity write")
	}
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 1 || rows[0].GetString("result") != "failed" {
		t.Fatal("sanitized failure event not retained")
	}
}
func TestActivityCursorAndDurableDeduplication(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	token, _ := user.NewAuthToken()
	for _, key := range []string{"one", "two", "two", "three"} {
		if err := writeActivity(app, activityEvent{Namespace: ns.Id, OperationKey: key, Source: "schedule", Action: "scheduled_job.dispatched", ActorKind: "schedule", Result: "accepted"}); err != nil {
			t.Fatal(err)
		}
	}
	var first struct {
		Items []struct {
			Sequence int64 `json:"sequence"`
		}
		Next string `json:"next_cursor"`
	}
	raw := activityCall(t, app, token, "GET", "/api/namespaces/"+ns.Id+"/activity?limit=2", "", 200)
	if json.Unmarshal(raw, &first) != nil || len(first.Items) != 2 || first.Next == "" {
		t.Fatalf("bad first page %s", raw)
	}
	activityCall(t, app, token, "GET", "/api/namespaces/"+ns.Id+"/activity?limit=2&cursor="+first.Next, "", 200)
	activityCall(t, app, token, "GET", "/api/namespaces/"+ns.Id+"/activity?source=api&cursor="+first.Next, "", 400)
	rows, _ := app.FindAllRecords("activity_events")
	if len(rows) != 3 {
		t.Fatal("durable duplicate not suppressed")
	}
	max := first.Items[0].Sequence
	for _, r := range rows {
		if err := app.Delete(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeActivity(app, activityEvent{Namespace: ns.Id, OperationKey: "after-prune", Source: "api", Action: "service.created"}); err != nil {
		t.Fatal(err)
	}
	rows, _ = app.FindAllRecords("activity_events")
	if int64(rows[0].GetFloat("sequence")) <= max {
		t.Fatal("sequence reused after pruning")
	}
}
func TestActivityAutomaticScheduleDispatchOnly(t *testing.T) {
	f := newScheduleFixture(t)
	f.p.scheduledHandlers["test.activity"] = testScheduledHandler{start: func(core.App, *core.Record, *core.Record, time.Time) (string, error) { return "queued-output", nil }}
	job := mustCreate(t, f.app, "scheduled_jobs", map[string]any{"namespace": f.ns.Id, "run_as": f.actor.Id, "name": "Audit schedule", "kind": "test.activity", "target_id": f.volume.Id, "expression": "* * * * *", "timezone": "UTC", "enabled": true, "next_run": time.Now().UTC().Add(-time.Minute)})
	now := time.Now().UTC()
	if _, err := f.p.dispatchScheduledJob(job.Id, now, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.p.dispatchScheduledJob(job.Id, now, false); err != nil {
		t.Fatal(err)
	}
	events, _ := f.app.FindAllRecords("activity_events")
	if len(events) != 1 || events[0].GetString("actor_kind") != "schedule" || events[0].GetString("result") != "accepted" {
		t.Fatalf("events: %s", activityJSON(events))
	}
}
func activityJSON(v any) string { raw, _ := json.Marshal(v); return string(raw) }

func TestActivityExternalWriteStreamsAndUnknown(t *testing.T) {
	app, svc, _ := domainFixture(t)
	p := &Platform{app: app}
	for _, interrupt := range []bool{false, true} {
		request := httptest.NewRequest("PUT", "/upload?signature=secret_canary", strings.NewReader("file_content_canary"))
		response := httptest.NewRecorder()
		e := &core.RequestEvent{App: app, Event: router.Event{Request: request, Response: response}}
		event := activityEvent{Namespace: svc.GetString("namespace"), Source: "s3", Action: "s3.object_written", ActorKind: "s3_key", ActorID: "credential", ResourceType: "volume", Details: map[string]any{"key": "notes.txt"}}
		err := p.externalActivity(e, event, func() error {
			if e.Response != response {
				t.Fatal("stream response was buffered")
			}
			raw, err := io.ReadAll(e.Request.Body)
			if err != nil || string(raw) != "file_content_canary" {
				t.Fatal("logger consumed upload body")
			}
			if interrupt {
				return e.InternalServerError("private_error_canary", nil)
			}
			return e.NoContent(200)
		})
		if (err != nil) != interrupt {
			t.Fatalf("unexpected error %v", err)
		}
	}
	rows, _ := app.FindRecordsByFilter("activity_events", "", "sequence", 0, 0)
	if len(rows) != 2 || rows[0].GetString("result") != "succeeded" || rows[1].GetString("result") != "unknown" {
		t.Fatal(activityJSON(rows))
	}
	for _, canary := range []string{"file_content_canary", "signature=secret_canary", "private_error_canary"} {
		if strings.Contains(activityJSON(rows), canary) {
			t.Fatal("sensitive data entered activity")
		}
	}
}

func TestActivityRuntimeUpgradeDispatchOnly(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "api", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	nextRuntime(t, app, current, "ready")
	for i := 0; i < 2; i++ {
		if err := reconcileRuntimeUpdates(app); err != nil {
			t.Fatal(err)
		}
	}
	rows, _ := app.FindAllRecords("activity_events")
	if len(rows) != 1 || rows[0].GetString("source") != "runtime_upgrade" || rows[0].GetString("actor_kind") != "system" || rows[0].GetString("result") != "accepted" {
		t.Fatalf("wrong automatic activity: %s", activityJSON(rows))
	}
	// Unrelated service saves remain excluded from activity.
	stored, _ := app.FindRecordById("services", svc.Id)
	stored.Set("stay_current", false)
	if err := app.Save(stored); err != nil {
		t.Fatal(err)
	}
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 1 {
		t.Fatal("background save generated an event")
	}
}

func TestActivityViewerAndRevokedCursor(t *testing.T) {
	app, svc, _ := domainFixture(t)
	namespace := svc.GetString("namespace")
	viewer, err := newUser(t, app, "activity-viewer")
	if err != nil {
		t.Fatal(err)
	}
	membership := mustCreate(t, app, "namespace_members", map[string]any{"namespace": namespace, "user": viewer.Id, "role": "viewer"})
	token, _ := viewer.NewAuthToken()
	for _, key := range []string{"a", "b"} {
		if err := writeActivity(app, activityEvent{Namespace: namespace, Source: "api", OperationKey: key, Action: "service.created"}); err != nil {
			t.Fatal(err)
		}
	}
	var page struct {
		Cursor string `json:"next_cursor"`
	}
	_ = json.Unmarshal(activityCall(t, app, token, "GET", "/api/namespaces/"+namespace+"/activity?limit=1", "", 200), &page)
	if page.Cursor == "" {
		t.Fatal("no next page")
	}
	if err := app.Delete(membership); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, token, "GET", "/api/namespaces/"+namespace+"/activity?cursor="+page.Cursor, "", 404)
}

func TestActivityRetentionAndPayloadBound(t *testing.T) {
	app, svc, _ := domainFixture(t)
	namespace := svc.GetString("namespace")
	event := activityEvent{Namespace: namespace, OperationKey: "old", Source: "api", Action: "service.updated", Details: map[string]any{"fields": strings.Repeat("long-key", 2000)}}
	if err := writeActivity(app, event); err != nil {
		t.Fatal(err)
	}
	rows, _ := app.FindAllRecords("activity_events")
	old := rows[0]
	if !strings.Contains(activityJSON(old.Get("details")), "truncated") {
		t.Fatal("unbounded details were not truncated")
	}
	if _, err := app.DB().NewQuery("UPDATE activity_events SET created={:created} WHERE id={:id}").Bind(map[string]any{"created": time.Now().UTC().AddDate(0, 0, -91).Format("2006-01-02 15:04:05.000Z"), "id": old.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	event.OperationKey = "recent"
	event.Details = nil
	if err := writeActivity(app, event); err != nil {
		t.Fatal(err)
	}
	if err := pruneActivity(app, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 1 || rows[0].GetString("operation_key") != "recent" {
		t.Fatal("retention removed recent data or kept expired data")
	}
}
