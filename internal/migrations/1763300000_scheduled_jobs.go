package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(scheduledJobsUp, scheduledJobsDown) }
func scheduledJobsUp(app core.App) error {
	ns, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	jobs := core.NewBaseCollection("scheduled_jobs")
	tenantRules(jobs, false)
	jobs.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "run_as", CollectionId: users.Id, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Max: 60},
		&core.TextField{Name: "kind", Required: true, Max: 100},
		&core.TextField{Name: "target_id", Required: true, Max: 15},
		&core.TextField{Name: "expression", Required: true, Max: 100},
		&core.TextField{Name: "timezone", Required: true, Max: 100},
		&core.JSONField{Name: "config", MaxSize: 16 << 10},
		&core.BoolField{Name: "enabled"},
		&core.DateField{Name: "next_run"},
		&core.DateField{Name: "last_run"},
		&core.TextField{Name: "last_run_id", Max: 15},
		&core.TextField{Name: "last_status", Max: 20},
		&core.TextField{Name: "last_error", Max: 1000},
		&core.TextField{Name: "maintenance_error", Max: 1000},
	)
	addTimestamps(jobs)
	jobs.AddIndex("idx_scheduled_jobs_due", false, "enabled, next_run", "")
	jobs.AddIndex("idx_scheduled_jobs_namespace", false, "namespace", "")
	if err = app.Save(jobs); err != nil {
		return err
	}
	runs := core.NewBaseCollection("scheduled_job_runs")
	tenantRules(runs, false)
	runs.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "job", CollectionId: jobs.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "run_key", Required: true, Max: 100},
		&core.DateField{Name: "scheduled_for", Required: true},
		&core.DateField{Name: "started_at", Required: true},
		&core.DateField{Name: "finished_at"},
		&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"running", "succeeded", "failed", "skipped"}},
		&core.TextField{Name: "kind", Required: true, Max: 100},
		&core.TextField{Name: "target_id", Required: true, Max: 15},
		&core.JSONField{Name: "config", MaxSize: 16 << 10},
		&core.TextField{Name: "result_id", Max: 100},
		&core.TextField{Name: "message", Max: 1000},
	)
	addTimestamps(runs)
	runs.AddIndex("idx_scheduled_runs_slot", true, "job, run_key", "")
	runs.AddIndex("idx_scheduled_runs_job", false, "job, started_at", "")
	runs.AddIndex("idx_scheduled_runs_status", false, "status", "")
	runs.AddIndex("idx_scheduled_runs_finished", false, "finished_at", "status != 'running'")
	if err = app.Save(runs); err != nil {
		return err
	}
	snapshots, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return err
	}
	// Text ownership survives schedule/history deletion; existing snapshots are never cascaded.
	snapshots.Fields.Add(&core.TextField{Name: "schedule_id", Max: 15}, &core.TextField{Name: "scheduled_run", Max: 15})
	snapshots.AddIndex("idx_volume_snapshots_schedule", false, "schedule_id", "")
	snapshots.AddIndex("idx_volume_snapshots_run", true, "scheduled_run", "scheduled_run != ''")
	return app.Save(snapshots)
}
func scheduledJobsDown(app core.App) error {
	snapshots, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return err
	}
	snapshots.Fields.RemoveByName("schedule_id")
	snapshots.Fields.RemoveByName("scheduled_run")
	snapshots.RemoveIndex("idx_volume_snapshots_schedule")
	snapshots.RemoveIndex("idx_volume_snapshots_run")
	if err = app.Save(snapshots); err != nil {
		return err
	}
	for _, name := range []string{"scheduled_job_runs", "scheduled_jobs"} {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return err
		}
		if err = app.Delete(c); err != nil {
			return err
		}
	}
	return nil
}
