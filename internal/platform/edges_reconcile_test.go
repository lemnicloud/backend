package platform

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Different whitespace and object key order are still the same JSON config.

func TestRunnerHeartbeatDoesNotWakeEdgeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "p", "cpu_overcommit": 1, "memory_overcommit": 1})
	runner := mustCreate(t, app, "runners", map[string]any{
		"name": "r1", "pool": pool.Id, "status": "ready",
		"password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef",
	})

	runnerChanged := p.notifier.wait()
	edgeChanged := p.edgeNotifier.wait()
	runner, _ = app.FindRecordById("runners", runner.Id)
	runner.Set("last_heartbeat", types.NowDateTime())
	runner.Set("applied_revision", 7)
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runnerChanged:
	default:
		t.Fatal("heartbeat did not wake runner watches")
	}
	select {
	case <-edgeChanged:
		t.Fatal("heartbeat woke the edge reconciler")
	default:
	}
}

func TestOnlyEdgeRelevantChangesWakeEdgeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)

	edgeChanged := p.edgeNotifier.wait()
	mustCreate(t, app, "platform_config", map[string]any{
		"key": "monitoring.public_url", "scope": "global", "value": "https://monitor.example",
	})
	select {
	case <-edgeChanged:
		t.Fatal("monitoring-only config woke the edge reconciler")
	default:
	}
	mustCreate(t, app, "platform_config", map[string]any{
		"key": "services.domain", "scope": "global", "value": "apps.example",
	})
	select {
	case <-edgeChanged:
	default:
		t.Fatal("services domain did not wake the edge reconciler")
	}

	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if err != nil || len(cells) == 0 {
		t.Fatalf("deployment cells: %v, %v", cells, err)
	}
	edgeChanged = p.edgeNotifier.wait()
	setCellState(t, app, cells[0], "running", "100.96.1.3")
	select {
	case <-edgeChanged:
	default:
		t.Fatal("cell readiness did not wake the edge reconciler")
	}

	edgeChanged = p.edgeNotifier.wait()
	cell, _ := app.FindRecordById("cells", cells[0].Id)
	cell.Set("restarts", cell.GetInt("restarts")+1)
	cell.Set("last_exit_reason", "test")
	if err := app.Save(cell); err != nil {
		t.Fatal(err)
	}
	select {
	case <-edgeChanged:
		t.Fatal("cell diagnostics woke the edge reconciler")
	default:
	}

	edgeChanged = p.edgeNotifier.wait()
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("logs_account_id", ns.GetInt("logs_account_id")+100)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	select {
	case <-edgeChanged:
	default:
		t.Fatal("namespace log account did not wake the edge reconciler")
	}
}
