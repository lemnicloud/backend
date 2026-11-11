package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

type testScheduledHandler struct {
	start func(core.App, *core.Record, *core.Record, time.Time) (string, error)
}

func (h testScheduledHandler) Validate(core.App, *core.Record) error { return nil }
func (h testScheduledHandler) Start(app core.App, job, run *core.Record, now time.Time) (string, error) {
	return h.start(app, job, run, now)
}
func (h testScheduledHandler) Poll(core.App, *core.Record) (jobProgress, error) {
	return jobProgress{Status: "succeeded"}, nil
}

type scheduleFixture struct {
	app                       *tests.TestApp
	p                         *Platform
	ns, actor, volume, runner *core.Record
}

func newScheduleFixture(t *testing.T) scheduleFixture {
	t.Helper()
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", 1e12)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	actor, err := app.FindFirstRecordByData("users", "handle", "erin")
	if err != nil {
		t.Fatal(err)
	}
	v := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "pool": runner.GetString("pool"), "name": "scheduled-data", "size_mb": 64})
	if err = applyVolumeStatus(context.Background(), app, v, api.VolumeStatus{Status: "ready", UsedBytes: 8192, LiveUsedBytes: 8192}); err != nil {
		t.Fatal(err)
	}
	p.runnerRPC().broker.replace(runner.Id, func() {}, runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS)
	return scheduleFixture{app, p, ns, actor, v, runner}
}
func (f scheduleFixture) job(t *testing.T, kind string, due time.Time, keep int) *core.Record {
	return mustCreate(t, f.app, "scheduled_jobs", map[string]any{"namespace": f.ns.Id, "run_as": f.actor.Id, "name": "Daily recovery", "kind": kind, "target_id": f.volume.Id, "expression": "* * * * *", "timezone": "UTC", "enabled": true, "next_run": due, "config": map[string]any{"keep_last": keep}})
}
func TestScheduledCronUTC(t *testing.T) {
	cases := []struct{ expr, zone, after, want string }{
		{"0 0 * * *", "UTC", "2026-11-11T00:01:00Z", "2026-11-12T00:00:00Z"},
		{"@daily", "", "2026-11-11T00:01:00+07:00", "2026-11-11T00:00:00Z"},
		{"15 * * * *", "UTC", "2026-11-11T07:31:00+07:00", "2026-11-11T01:15:00Z"},
		{"0 0 1 * MON", "UTC", "2026-11-01T00:01:00Z", "2026-11-02T00:00:00Z"},
	}
	for _, c := range cases {
		schedule, err := scheduledCron(c.expr, c.zone)
		if err != nil {
			t.Fatal(err)
		}
		after, _ := time.Parse(time.RFC3339, c.after)
		if got := schedule.Next(after).UTC().Format(time.RFC3339); got != c.want {
			t.Fatalf("%s %s: %s, want %s", c.expr, c.zone, got, c.want)
		}
	}
	for _, expr := range []string{"* * * * * *", "@every 1s", "CRON_TZ=UTC * * * * *", "99 * * * *"} {
		if _, err := scheduledCron(expr, "UTC"); err == nil {
			t.Fatalf("accepted %s", expr)
		}
	}
	for _, zone := range []string{"Asia/Jakarta", "America/New_York", "Local", "Not/AZone"} {
		if _, err := scheduledCron("@daily", zone); err == nil {
			t.Fatalf("accepted non-UTC timezone %s", zone)
		}
	}
}
func TestScheduledJobsPersistenceAndDeduplication(t *testing.T) {
	f := newScheduleFixture(t)
	now := time.Now().UTC().Truncate(time.Minute)
	var starts atomic.Int32
	f.p.scheduledHandlers["test.noop"] = testScheduledHandler{start: func(core.App, *core.Record, *core.Record, time.Time) (string, error) {
		starts.Add(1)
		return "output", nil
	}}
	job := f.job(t, "test.noop", now.Add(-24*time.Hour), 0)
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := f.p.dispatchScheduledJob(job.Id, now, false); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if starts.Load() != 1 {
		t.Fatalf("duplicate dispatch: %d", starts.Load())
	}
	runs, err := f.app.FindAllRecords("scheduled_job_runs", dbx.HashExp{"job": job.Id})
	if err != nil || len(runs) != 1 {
		t.Fatal(err, len(runs))
	}
	current, _ := f.app.FindRecordById("scheduled_jobs", job.Id)
	if !current.GetDateTime("next_run").Time().After(now) {
		t.Fatal("missed intervals did not coalesce")
	}
	restarted := &Platform{app: f.app, scheduledHandlers: f.p.scheduledHandlers}
	if err = restarted.tickScheduledJobs(now.Add(30 * time.Second)); err != nil {
		t.Fatal(err)
	}
	run, _ := f.app.FindRecordById("scheduled_job_runs", runs[0].Id)
	if run.GetString("status") != "succeeded" || starts.Load() != 1 {
		t.Fatal("recovery did not observe original run")
	}
	if err = restarted.tickScheduledJobs(now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if starts.Load() != 2 {
		t.Fatalf("next occurrence did not run: %d", starts.Load())
	}
}
func TestScheduledJobFailureRollsBackEffect(t *testing.T) {
	f := newScheduleFixture(t)
	now := time.Now().UTC()
	f.p.scheduledHandlers["test.rollback"] = testScheduledHandler{start: func(app core.App, _, _ *core.Record, _ time.Time) (string, error) {
		c, _ := app.FindCollectionByNameOrId("platform_config")
		r := core.NewRecord(c)
		r.Set("key", "test.scheduled_rollback")
		r.Set("scope", "global")
		r.Set("value", 1)
		if err := app.Save(r); err != nil {
			return "", err
		}
		return "", apis.NewBadRequestError("Test failure after an effect.", nil)
	}}
	job := f.job(t, "test.rollback", now, 0)
	run, err := f.p.dispatchScheduledJob(job.Id, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if run.GetString("status") != "failed" || !strings.Contains(run.GetString("message"), "Test failure") {
		t.Fatalf("failure not recorded: %+v", run)
	}
	if _, err = f.app.FindFirstRecordByData("platform_config", "key", "test.scheduled_rollback"); err == nil {
		t.Fatal("failed dispatch left an effect")
	}
}
func TestScheduledSnapshotCompletionOverlapAndAuthority(t *testing.T) {
	f := newScheduleFixture(t)
	now := time.Now().UTC()
	job := f.job(t, "volume.snapshot", now, 0)
	run, err := f.p.dispatchScheduledJob(job.Id, now, false)
	if err != nil || run.GetString("status") != "running" {
		t.Fatal(err, run)
	}
	s, err := f.app.FindRecordById("volume_snapshots", run.GetString("result_id"))
	if err != nil {
		t.Fatal(err)
	}
	if s.GetString("schedule_id") != job.Id || s.GetString("scheduled_run") != run.Id {
		t.Fatal("ownership missing")
	}
	second, err := f.p.dispatchScheduledJob(job.Id, now, true)
	if err != nil || second.GetString("status") != "skipped" {
		t.Fatal(err, second)
	}
	if err = applyVolumeStatus(context.Background(), f.app, f.volume, api.VolumeStatus{Status: "ready", UsedBytes: 8192, LiveUsedBytes: 8192, Snapshots: []api.VolumeSnapshotStatus{{ID: s.Id, Status: "ready"}}}); err != nil {
		t.Fatal(err)
	}
	if err = f.p.pollScheduledRun(run.Id, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	completed, _ := f.app.FindRecordById("scheduled_job_runs", run.Id)
	if completed.GetString("status") != "succeeded" {
		t.Fatal("queue acceptance confused with completion")
	}
	f.actor.Set("approved", false)
	if err = f.app.Save(f.actor); err != nil {
		t.Fatal(err)
	}
	denied, err := f.p.dispatchScheduledJob(job.Id, now.Add(2*time.Minute), false)
	if err != nil || denied.GetString("status") != "failed" || denied.GetString("result_id") != "" {
		t.Fatal(err, denied)
	}
	count, _ := f.app.CountRecords("volume_snapshots", dbx.HashExp{"schedule_id": job.Id})
	if count != 1 {
		t.Fatalf("disabled actor created snapshot: %d", count)
	}
}
func TestSnapshotScheduleRetention(t *testing.T) {
	f := newScheduleFixture(t)
	now := time.Now().UTC()
	job := f.job(t, "volume.snapshot", now.Add(time.Hour), 2)
	makeSnapshot := func(schedule string, age int) *core.Record {
		s := mustCreate(t, f.app, "volume_snapshots", map[string]any{"namespace": f.ns.Id, "volume": f.volume.Id, "runner": f.runner.Id, "name": "Recovery point", "desired_state": "present", "status": "ready", "captured": true, "size_mb": 64, "schedule_id": schedule})
		_, err := f.app.DB().NewQuery("UPDATE volume_snapshots SET created = {:time} WHERE id = {:id}").Bind(dbx.Params{"time": now.Add(-time.Duration(age) * time.Hour).Format(types.DefaultDateLayout), "id": s.Id}).Execute()
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	oldest := makeSnapshot(job.Id, 5)
	older := makeSnapshot(job.Id, 4)
	makeSnapshot(job.Id, 3)
	makeSnapshot(job.Id, 2)
	manual := makeSnapshot("", 10)
	foreign := makeSnapshot("other-schedule", 10)
	pending := mustCreate(t, f.app, "volume_snapshots", map[string]any{"namespace": f.ns.Id, "volume": f.volume.Id, "runner": f.runner.Id, "name": "Not ready", "desired_state": "present", "status": "pending", "size_mb": 64, "schedule_id": job.Id})
	restore := mustCreate(t, f.app, "volumes", map[string]any{"namespace": f.ns.Id, "pool": f.runner.GetString("pool"), "name": "unfinished-restore", "size_mb": 64, "copy_from": f.volume.Id, "restore_snapshot": oldest.Id})
	if err := f.p.tickScheduledJobs(now); err != nil {
		t.Fatal(err)
	}
	check := func(s *core.Record, want string) {
		t.Helper()
		current, _ := f.app.FindRecordById("volume_snapshots", s.Id)
		if current.GetString("desired_state") != want {
			t.Fatalf("%s: %s", s.Id, current.GetString("desired_state"))
		}
	}
	check(oldest, "present")
	check(older, "deleted")
	check(manual, "present")
	check(foreign, "present")
	check(pending, "present")
	current, _ := f.app.FindRecordById("scheduled_jobs", job.Id)
	if current.GetString("maintenance_error") == "" {
		t.Fatal("blocked retention not surfaced")
	}
	if err := applyVolumeStatus(context.Background(), f.app, restore, api.VolumeStatus{Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	if err := f.p.tickScheduledJobs(now); err != nil {
		t.Fatal(err)
	}
	check(oldest, "deleted")
	current, _ = f.app.FindRecordById("scheduled_jobs", job.Id)
	if current.GetString("maintenance_error") != "" {
		t.Fatal("retention did not recover")
	}
	current.Set("config", map[string]any{"keep_last": 0})
	if err := f.app.Save(current); err != nil {
		t.Fatal(err)
	}
	if err := (snapshotJobHandler{p: f.p}).Maintain(f.app, current); err != nil {
		t.Fatal(err)
	}
	extra := makeSnapshot(job.Id, 1)
	if err := (snapshotJobHandler{p: f.p}).Maintain(f.app, current); err != nil {
		t.Fatal(err)
	}
	check(extra, "present")
	current.Set("config", map[string]any{"keep_last": 1})
	current.Set("enabled", false)
	if err := f.app.Save(current); err != nil {
		t.Fatal(err)
	}
	if err := f.p.tickScheduledJobs(now); err != nil {
		t.Fatal(err)
	}
	check(extra, "present")
	check(manual, "present")
	check(foreign, "present")
}

func TestScheduledJobAPI(t *testing.T) {
	f := newScheduleFixture(t)
	viewer, _ := newUser(t, f.app, "cronviewer")
	_, _ = newUser(t, f.app, "cronstranger")
	mustCreate(t, f.app, "namespace_members", map[string]any{"namespace": f.ns.Id, "user": viewer.Id, "role": "viewer"})
	srv := serveApp(t, f.app)
	base := "/api/namespaces/" + f.ns.Id + "/scheduled-jobs"
	token := userToken(t, f.app, "erin")
	request := func(method, path, auth, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	body := fmt.Sprintf(`{"name":"Nightly snapshots","kind":"volume.snapshot","target_id":"%s","expression":"0 0 * * *","timezone":"UTC","enabled":true,"config":{"keep_last":0}}`, f.volume.Id)
	for _, auth := range []string{userToken(t, f.app, "cronviewer"), userToken(t, f.app, "cronstranger")} {
		if code, _ := request("POST", base, auth, body); code != 404 {
			t.Fatalf("unauthorized create %d", code)
		}
	}
	for _, bad := range []string{strings.Replace(body, "0 0 * * *", "not-cron", 1), strings.Replace(body, `"timezone":"UTC"`, `"timezone":"Asia/Jakarta"`, 1), strings.Replace(body, `"keep_last":0`, `"keep_last":-1`, 1), strings.Replace(body, `"kind":"volume.snapshot"`, `"kind":"shell.arbitrary"`, 1)} {
		if code, b := request("POST", base, token, bad); code != 400 {
			t.Fatalf("invalid schedule: %d %s", code, b)
		}
	}
	// Cross-namespace targets are refused even when the caller knows their id.
	stranger, _ := f.app.FindFirstRecordByData("users", "handle", "cronstranger")
	otherNS, _ := f.app.FindFirstRecordByData("namespaces", "personal_for", stranger.Id)
	other := mustCreate(t, f.app, "volumes", map[string]any{"namespace": otherNS.Id, "pool": f.runner.GetString("pool"), "name": "other-data", "size_mb": 64})
	if code, _ := request("POST", base, token, strings.Replace(body, f.volume.Id, other.Id, 1)); code != 404 {
		t.Fatalf("accepted cross-namespace target: %d", code)
	}
	code, b := request("POST", base, token, body)
	if code != 200 {
		t.Fatalf("create: %d %s", code, b)
	}
	var job struct {
		ID   string `json:"id"`
		Next string `json:"next_run"`
	}
	if err := json.Unmarshal(b, &job); err != nil || job.ID == "" || job.Next == "" {
		t.Fatal(err, string(b))
	}

	stored, err := f.app.FindRecordById("scheduled_jobs", job.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.GetString("run_as") != f.actor.Id {
		t.Fatal("execution account not owned by the server")
	}
	if code, _ = request("POST", "/api/collections/scheduled_jobs/records", token, body); code != 403 {
		t.Fatalf("records API allowed schedule creation: %d", code)
	}
	if code, _ = request("GET", base, userToken(t, f.app, "cronviewer"), ""); code != 200 {
		t.Fatalf("viewer list %d", code)
	}
	if code, _ = request("GET", base, userToken(t, f.app, "cronstranger"), ""); code != 404 {
		t.Fatalf("outsider list %d", code)
	}
	if code, _ = request("POST", base+"/"+job.ID+"/run", userToken(t, f.app, "cronviewer"), ""); code != 404 {
		t.Fatalf("viewer execution %d", code)
	}
	if code, b = request("DELETE", "/api/collections/volumes/records/"+f.volume.Id, token, ""); code != 400 || !strings.Contains(string(b), "schedules") {
		t.Fatalf("source deletion allowed while scheduled: %d %s", code, b)
	}
	paused := strings.Replace(body, `"enabled":true`, `"enabled":false`, 1)
	if code, b = request("PUT", base+"/"+job.ID, token, paused); code != 200 {
		t.Fatalf("pause: %d %s", code, b)
	}
	if code, b = request("POST", base+"/"+job.ID+"/run", token, ""); code != 202 || !strings.Contains(string(b), `"status":"running"`) {
		t.Fatalf("manual paused execution: %d %s", code, b)
	}
	if code, b = request("GET", base+"/"+job.ID+"/runs", userToken(t, f.app, "cronviewer"), ""); code != 200 || !strings.Contains(string(b), `"status":"running"`) {
		t.Fatalf("history: %d %s", code, b)
	}
	if code, b = request("DELETE", base+"/"+job.ID, token, ""); code != 204 {
		t.Fatalf("delete schedule: %d %s", code, b)
	}
	if n, _ := f.app.CountRecords("scheduled_job_runs", dbx.HashExp{"job": job.ID}); n != 0 {
		t.Fatal("schedule history not removed")
	}
	if n, _ := f.app.CountRecords("volume_snapshots", dbx.HashExp{"schedule_id": job.ID}); n != 1 {
		t.Fatal("schedule deletion removed existing snapshots")
	}
}

func TestScheduledSnapshotOfflineRunnerAndPause(t *testing.T) {
	f := newScheduleFixture(t)
	now := time.Now().UTC()
	job := f.job(t, "volume.snapshot", now, 0)
	f.p.runnerSrv.broker.end(f.p.runnerSrv.broker.current(f.runner.Id))
	run, err := f.p.dispatchScheduledJob(job.Id, now, false)
	if err != nil || run.GetString("status") != "skipped" || run.GetString("result_id") != "" {
		t.Fatal(err, run)
	}
	if n, _ := f.app.CountRecords("volume_snapshots"); n != 0 {
		t.Fatal("offline dispatch created work")
	}
	f.p.runnerSrv.broker.replace(f.runner.Id, func() {}, runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS)
	current, _ := f.app.FindRecordById("scheduled_jobs", job.Id)
	current.Set("enabled", false)
	if err = f.app.Save(current); err != nil {
		t.Fatal(err)
	}
	if run, err = f.p.dispatchScheduledJob(job.Id, now.Add(time.Minute), false); err != nil || run != nil {
		t.Fatal("paused job dispatched", err, run)
	}
	current.Set("enabled", true)
	if err = f.app.Save(current); err != nil {
		t.Fatal(err)
	}
	if run, err = f.p.dispatchScheduledJob(job.Id, now.Add(time.Minute), false); err != nil || run.GetString("status") != "running" {
		t.Fatal("job did not recover", err, run)
	}
}

func TestScheduledJobPreviewAndDetail(t *testing.T) {
	f := newScheduleFixture(t)
	viewer, _ := newUser(t, f.app, "previewviewer")
	_, _ = newUser(t, f.app, "previewstranger")
	mustCreate(t, f.app, "namespace_members", map[string]any{"namespace": f.ns.Id, "user": viewer.Id, "role": "viewer"})
	job := f.job(t, "volume.snapshot", time.Now().UTC().Add(time.Hour), 0)
	srv := serveApp(t, f.app)
	base := "/api/namespaces/" + f.ns.Id + "/scheduled-jobs"
	request := func(method, path, auth, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	token := userToken(t, f.app, "previewviewer")
	code, b := request("GET", base+"/"+job.Id, token, "")
	if code != 200 || !strings.Contains(string(b), job.Id) {
		t.Fatalf("reader detail: %d %s", code, b)
	}
	if code, _ = request("GET", base+"/"+job.Id, userToken(t, f.app, "previewstranger"), ""); code != 404 {
		t.Fatalf("outsider detail: %d", code)
	}
	if code, _ = request("GET", base+"/missing", token, ""); code != 404 {
		t.Fatalf("missing detail: %d", code)
	}
	started := time.Now().UTC()
	code, b = request("POST", base+"/preview", token, `{"expression":"0 0 * * *","timezone":"UTC"}`)
	if code != 200 {
		t.Fatalf("preview: %d %s", code, b)
	}
	var preview struct {
		Next     []time.Time `json:"next_runs"`
		Timezone string      `json:"timezone"`
	}
	if err := json.Unmarshal(b, &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Next) != 5 || preview.Timezone != "UTC" {
		t.Fatalf("preview result: %s", b)
	}
	zone := time.UTC
	previous := started
	for _, next := range preview.Next {
		local := next.In(zone)
		if !next.After(previous) || local.Hour() != 0 || local.Minute() != 0 {
			t.Fatalf("wrong future occurrence: %v", next)
		}
		previous = next
	}
	for _, body := range []string{`{"expression":"not a cron","timezone":"UTC"}`, `{"expression":"@every 1s","timezone":"UTC"}`, `{"expression":"0 0 30 2 *","timezone":"UTC"}`, `{"expression":"0 0 * * *","timezone":"Not/AZone"}`, `{"expression":"0 0 * * *","timezone":"Asia/Jakarta"}`} {
		if code, b = request("POST", base+"/preview", token, body); code != 400 {
			t.Fatalf("invalid preview accepted: %d %s", code, b)
		}
	}
	if code, _ = request("POST", base+"/preview", userToken(t, f.app, "previewstranger"), `{"expression":"@daily"}`); code != 404 {
		t.Fatalf("outsider preview: %d", code)
	}
	if code, b = request("POST", base+"/preview", token, `{"expression":"@hourly"}`); code != 200 || !strings.Contains(string(b), `"timezone":"UTC"`) {
		t.Fatalf("default timezone: %d %s", code, b)
	}
	if n, _ := f.app.CountRecords("scheduled_jobs"); n != 1 {
		t.Fatal("preview changed stored jobs")
	}
	if n, _ := f.app.CountRecords("scheduled_job_runs"); n != 0 {
		t.Fatal("preview created a run")
	}
	if n, _ := f.app.CountRecords("volume_snapshots"); n != 0 {
		t.Fatal("preview created a snapshot")
	}
}
