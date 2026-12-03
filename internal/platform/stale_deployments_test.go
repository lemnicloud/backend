package platform

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
)

func TestStayCurrentClosesSupersededDeployments(t *testing.T) {
	for _, kind := range []string{"deploy", "env_change", "upgrade"} {
		for _, status := range []string{"checking_out", "rolling_out"} {
			t.Run(kind+"/"+status, func(t *testing.T) {
				app, svc, current, _ := reuseFixture(t, "/", "")
				saveRecord(t, app, svc, map[string]any{"stay_current": true})
				// Emulate a deployment left active after a newer release took over.
				old := mustCreate(t, app, "releases", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "version": 0, "status": "ready"})
				dep := mustCreate(t, app, "deployments", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "release": old.Id, "kind": kind, "status": status})
				rv := nextRuntime(t, app, current, "ready")
				eventsBefore, _ := app.CountRecords("activity_events")
				if err := updateDeployments(app, svc.Id); err != nil {
					t.Fatal(err)
				}
				stale, _ := app.FindRecordById("deployments", dep.Id)
				if stale.GetString("status") != "failed" {
					t.Fatal("superseded deployment stayed active")
				}
				eventsAfter, _ := app.CountRecords("activity_events")
				if eventsBefore != eventsAfter {
					t.Fatal("status reconciliation emitted activity")
				}
				// Restore legacy state to exercise scheduler recovery without a runner report.
				saveRecord(t, app, stale, map[string]any{"status": status})
				if err := reconcileRuntimeUpdates(app); err != nil {
					t.Fatal(err)
				}
				if newestRelease(t, app, svc.Id).GetString("runtime_version") != rv.Id {
					t.Fatal("stale deployment blocked automatic upgrade")
				}
				deps, _ := app.FindAllRecords("deployments", dbx.HashExp{"service": svc.Id, "kind": "upgrade"})
				found := false
				for _, d := range deps {
					if d.Id != dep.Id {
						found = true
					}
				}
				if !found {
					t.Fatal("upgrade not requested")
				}
			})
		}
	}
}

func TestDeploymentReconciliationKeepsNewerBuild(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	rel := mustCreate(t, app, "releases", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "version": current.GetInt("version") + 1, "status": "queued"})
	dep := mustCreate(t, app, "deployments", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "release": rel.Id, "kind": "deploy", "status": "checking_out"})
	if err := updateDeployments(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	stored, _ := app.FindRecordById("deployments", dep.Id)
	if stored.GetString("status") != "checking_out" {
		t.Fatal("legitimate pending deployment was closed")
	}
}

func TestDeploymentStatusFollowsReleaseBuild(t *testing.T) {
	app, svc, _, _ := reuseFixture(t, "/", "")
	rel := mustCreate(t, app, "releases", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "version": 1000, "status": "checking_out"})
	dep := mustCreate(t, app, "deployments", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "release": rel.Id, "kind": "deploy", "status": "checking_out"})
	status := func() string {
		d, _ := app.FindRecordById("deployments", dep.Id)
		return d.GetString("status")
	}
	saveRecord(t, app, rel, map[string]any{"status": "building"})
	if err := updateDeployments(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "building" {
		t.Fatalf("deployment status = %q while release is building", got)
	}
	saveRecord(t, app, rel, map[string]any{"status": "failed", "error": "boom"})
	if err := updateDeployments(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	if got := status(); got != "failed" {
		t.Fatalf("deployment status = %q after build failed", got)
	}
}
