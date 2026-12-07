package platform

import (
	"context"
	"testing"
	"time"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func enableOnDemand(t *testing.T, app core.App, svc *core.Record) {
	t.Helper()
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("ondemand", true)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	svc, err = app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("ondemand", true)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
}

func TestOnDemandLifecycleAndMinimumCharge(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err) // idle sleep, from an awake service
	}
	current := func() *core.Record {
		t.Helper()
		s, err := app.FindRecordById("services", svc.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	allocated := func() []*core.Record {
		t.Helper()
		rows, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	if s, _ := rollout(app, current(), rel); s != "succeeded" || len(allocated()) != 0 {
		t.Fatal("sleeping deployment started a cell or hung")
	}
	rt, _ := app.FindRecordById("runtimes", svc.GetString("runtime"))
	rt.Set("ondemand", false)
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if result, err := wakeService(app, svc.Id); err != nil || result != "accepted" {
			t.Fatal(result, err)
		}
	}
	rows := allocated()
	if len(rows) != 1 || current().GetDateTime("waking_since").IsZero() {
		t.Fatal("repeated wake must allocate once")
	}
	report := func(c *core.Record, state string, ready bool) {
		t.Helper()
		if err := applyCellStatus(context.Background(), app, c, api.CellStatus{ActualState: state, Ready: ready, IP: "127.0.0.1"}); err != nil {
			t.Fatal(err)
		}
	}
	report(rows[0], "failed", false)
	if len(allocated()) != 0 || !current().GetDateTime("waking_since").IsZero() {
		t.Fatal("failed wake was left active")
	}
	report(rows[0], "stopped", false)
	metric := func(want int) {
		t.Helper()
		values, err := serviceCellCounts(app)
		if err != nil {
			t.Fatal(err)
		}
		for k, v := range values {
			if k.serviceID == svc.Id && v == want {
				return
			}
		}
		t.Fatalf("expected %d in %v", want, values)
	}
	metric(1)
	if err := expireOnDemandWakes(app, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	metric(0)
	if _, err := wakeService(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	if err := expireOnDemandWakes(app, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if len(allocated()) != 0 || !current().GetDateTime("waking_since").IsZero() {
		t.Fatal("wake timeout did not retire")
	}
	if _, err := wakeService(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	c := allocated()[0]
	report(c, "running", true)
	if !current().GetDateTime("waking_since").IsZero() {
		t.Fatal("ready wake marker remained")
	}
	kproxyEdge(t, app)
	p := &Platform{app: app, shells: newShellHub()}
	sleep := func(allocation string, want bool) {
		t.Helper()
		ok, err := p.sleepIdleService(svc.Id, allocation)
		if err != nil || ok != want {
			t.Fatalf("idle %s: got %t err=%v", allocation, ok, err)
		}
	}
	sleep(c.Id, false)
	setCellState(t, app, c, "running", "127.0.0.1")
	sleep("previous", false)
	done := p.beginInteractive(svc.Id)
	sleep(c.Id, false)
	done()
	sleep(c.Id, true)
	if len(allocated()) != 0 {
		t.Fatal("idle did not retire")
	}
	s := current()
	s.Set("desired_state", "stopped")
	if err := app.Save(s); err != nil {
		t.Fatal(err)
	}
	if result, err := wakeService(app, svc.Id); err != nil || result != "rejected" {
		t.Fatal(result, err)
	}
	s = current()
	s.Set("desired_state", "running")
	if err := app.Save(s); err != nil {
		t.Fatal(err)
	}
	if !current().GetBool("ondemand") || len(allocated()) != 0 {
		t.Fatal("restart must preserve sleeping mode")
	}
	s = current()
	s.Set("ondemand", false)
	if err := app.Save(s); err != nil {
		t.Fatal(err)
	}
	if len(allocated()) != 1 {
		t.Fatal("always-on mode did not start a cell")
	}
	s = current()
	s.Set("ondemand", true)
	if err := app.Save(s); err == nil {
		t.Fatal("disabled runtime accepted new on-demand mode")
	}
}

func TestOnDemandDeploymentWakesSleepingService(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	next := mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready",
		"runner": rel.GetString("runner"), "commit_sha": "def456", "port": 3000,
		"runtime_version": rel.GetString("runtime_version"),
	})
	dep := mustCreate(t, app, "deployments", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "release": next.Id,
		"from_release": rel.Id, "kind": "deploy", "status": "rolling_out",
	})
	if err := setRelease(app, svc.Id, next); err != nil {
		t.Fatal(err)
	}
	fresh, err := app.FindRecordById("services", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	if fresh.GetDateTime("waking_since").IsZero() {
		t.Fatal("deployment did not wake the sleeping service")
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": next.Id, "desired_state": "running"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cells) != 1 {
		t.Fatalf("deployment allocated %d cells", len(cells))
	}
	if status, msg := rollout(app, fresh, next); status != "" {
		t.Fatalf("rollout before the cell was ready: %s %s", status, msg)
	}
	if err := applyCellStatus(context.Background(), app, cells[0], api.CellStatus{ActualState: "running", Ready: true, IP: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	fresh, _ = app.FindRecordById("services", svc.Id)
	if !fresh.GetDateTime("waking_since").IsZero() {
		t.Fatal("wake marker remained after the cell was ready")
	}
	if status, msg := rollout(app, fresh, next); status != "succeeded" {
		t.Fatalf("rollout after the cell was ready: %s %s", status, msg)
	}
	finished, _ := app.FindRecordById("deployments", dep.Id)
	if finished.GetString("status") != "succeeded" {
		t.Fatalf("deployment finished %q", finished.GetString("status"))
	}
}

func TestOnDemandFailedDeploymentWakeFailsRollout(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	next := mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready",
		"runner": rel.GetString("runner"), "commit_sha": "def456", "port": 3000,
		"runtime_version": rel.GetString("runtime_version"),
	})
	if err := setRelease(app, svc.Id, next); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": next.Id, "desired_state": "running"})
	if len(cells) != 1 {
		t.Fatalf("deployment allocated %d cells", len(cells))
	}
	if err := applyCellStatus(context.Background(), app, cells[0], api.CellStatus{ActualState: "failed", LastExitReason: "exit 1"}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("services", svc.Id)
	if !fresh.GetDateTime("waking_since").IsZero() {
		t.Fatal("failed wake marker remained")
	}
	if status, _ := rollout(app, fresh, next); status != "failed" {
		t.Fatalf("failed deployment wake reported %q", status)
	}
}

func TestOnDemandWakeTimeoutFailsDeployment(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	next := mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready",
		"runner": rel.GetString("runner"), "commit_sha": "def456", "port": 3000,
		"runtime_version": rel.GetString("runtime_version"),
	})
	dep := mustCreate(t, app, "deployments", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "release": next.Id,
		"from_release": rel.Id, "kind": "deploy", "status": "rolling_out",
	})
	if err := setRelease(app, svc.Id, next); err != nil {
		t.Fatal(err)
	}
	if err := expireOnDemandWakes(app, time.Now().Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("deployments", dep.Id)
	if fresh.GetString("status") != "failed" {
		t.Fatalf("timed-out deployment wake left the rollout %q", fresh.GetString("status"))
	}
}

func TestOnDemandStayCurrentWakesService(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	enableOnDemand(t, app, svc)
	if err := retireOnDemand(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	rv := nextRuntime(t, app, current, "ready")
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	next := newestRelease(t, app, svc.Id)
	if next.Id == current.Id || next.GetString("runtime_version") != rv.Id {
		t.Fatalf("Stay Current did not create a runtime release: %v", next.FieldsData())
	}
	if err := applyReleaseStatus(context.Background(), app, next, api.ReleaseStatus{Status: "ready", CommitSHA: current.GetString("commit_sha")}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("services", svc.Id)
	if fresh.GetString("release") != next.Id || fresh.GetDateTime("waking_since").IsZero() {
		t.Fatal("Stay Current did not wake the sleeping service")
	}
	cell, err := app.FindFirstRecordByFilter("cells", "service = {:svc} && release = {:rel} && desired_state = 'running'",
		dbx.Params{"svc": svc.Id, "rel": next.Id})
	if err != nil || cell == nil {
		t.Fatalf("Stay Current allocated no cell: %v", err)
	}
}

func TestOnDemandAwakeDeploymentKeepsHealthyCell(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": rel.Id, "desired_state": "running"})
	if len(cells) != 1 {
		t.Fatalf("first release allocated %d cells", len(cells))
	}
	healthy := cells[0]
	if err := applyCellStatus(context.Background(), app, healthy, api.CellStatus{ActualState: "running", Ready: true, IP: "127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	enableOnDemand(t, app, svc)
	next := mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready",
		"runner": rel.GetString("runner"), "commit_sha": "def456", "port": 3000,
		"runtime_version": rel.GetString("runtime_version"),
	})
	if err := setRelease(app, svc.Id, next); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("services", svc.Id)
	if !fresh.GetDateTime("waking_since").IsZero() {
		t.Fatal("an awake deployment must not mark the service waking")
	}
	replacement, _ := app.FindFirstRecordByFilter("cells", "service = {:svc} && release = {:rel} && desired_state = 'running'",
		dbx.Params{"svc": svc.Id, "rel": next.Id})
	if replacement == nil {
		t.Fatal("awake deployment did not replace the cell")
	}
	if err := applyCellStatus(context.Background(), app, replacement, api.CellStatus{ActualState: "failed", LastExitReason: "exit 1"}); err != nil {
		t.Fatal(err)
	}
	kept, _ := app.FindRecordById("cells", healthy.Id)
	if kept.GetString("desired_state") != "running" {
		t.Fatal("a failed replacement retired the healthy cell")
	}
}

func TestOnDemandUsageEstimate(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	enableOnDemand(t, app, svc)
	svc, _ = app.FindRecordById("services", svc.Id)
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	tier.Set("credits_per_hour", 4000)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB().Update("services", dbx.Params{"desired_state": "running"}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	u, err := namespaceUsage(app, svc.GetString("namespace"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	// One cell at a quarter of the time, kept out of the billed hourly rate.
	if u.OndemandEstimatedCreditsPerHour != 1000 || u.CreditsPerHour != 0 {
		t.Fatalf("estimate = %v, hourly = %v", u.OndemandEstimatedCreditsPerHour, u.CreditsPerHour)
	}
	if _, err := app.DB().Update("services", dbx.Params{"desired_state": "stopped"}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	if u, _ := namespaceUsage(app, svc.GetString("namespace"), "", ""); u.OndemandEstimatedCreditsPerHour != 0 {
		t.Fatalf("stopped service estimate = %v", u.OndemandEstimatedCreditsPerHour)
	}
}
