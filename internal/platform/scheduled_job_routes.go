package platform

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type scheduledJobRequest struct {
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	TargetID   string          `json:"target_id"`
	Expression string          `json:"expression"`
	Timezone   string          `json:"timezone"`
	Enabled    bool            `json:"enabled"`
	Config     json.RawMessage `json:"config"`
}

func (p *Platform) bindScheduledJobRoutes(se *core.ServeEvent) {
	se.Router.GET("/api/namespaces/{id}/scheduled-jobs", p.listScheduledJobs).Bind(apis.RequireAuth("users"))
	se.Router.GET("/api/namespaces/{id}/scheduled-jobs/{job}", p.getScheduledJob).Bind(apis.RequireAuth("users"))
	se.Router.POST("/api/namespaces/{id}/scheduled-jobs/preview", p.previewScheduledJob).Bind(apis.RequireAuth("users"), apis.BodyLimit(4<<10))
	se.Router.POST("/api/namespaces/{id}/scheduled-jobs", requireApproved(p.saveScheduledJob)).Bind(apis.RequireAuth("users"), apis.BodyLimit(32<<10))
	se.Router.PUT("/api/namespaces/{id}/scheduled-jobs/{job}", requireApproved(p.saveScheduledJob)).Bind(apis.RequireAuth("users"), apis.BodyLimit(32<<10))
	se.Router.DELETE("/api/namespaces/{id}/scheduled-jobs/{job}", requireApproved(p.deleteScheduledJob)).Bind(apis.RequireAuth("users"))
	se.Router.POST("/api/namespaces/{id}/scheduled-jobs/{job}/run", requireApproved(p.runScheduledJob)).Bind(apis.RequireAuth("users"))
	se.Router.GET("/api/namespaces/{id}/scheduled-jobs/{job}/runs", p.listScheduledRuns).Bind(apis.RequireAuth("users"))
}
func scheduledNamespaceAccess(app core.App, ns, user string, write bool) error {
	namespace, err := app.FindRecordById("namespaces", ns)
	if err != nil {
		return apis.NewNotFoundError("Namespace not found.", nil)
	}
	field := "readers"
	if write {
		field = "writers"
	}
	if !hasNamespaceAccess(app, namespace, user, field) {
		return apis.NewNotFoundError("Namespace not found.", nil)
	}
	if write {
		actor, err := app.FindRecordById("users", user)
		if err != nil || !actor.GetBool("approved") {
			return apis.NewForbiddenError("An approved account is required to manage schedules.", nil)
		}
	}
	return nil
}
func scheduledJobInNamespace(app core.App, namespace, id string) (*core.Record, error) {
	job, err := app.FindRecordById("scheduled_jobs", id)
	if err != nil || job.GetString("namespace") != namespace {
		return nil, apis.NewNotFoundError("Schedule not found.", nil)
	}
	return job, nil
}
func (p *Platform) listScheduledJobs(e *core.RequestEvent) error {
	ns := e.Request.PathValue("id")
	if err := scheduledNamespaceAccess(e.App, ns, e.Auth.Id, false); err != nil {
		return err
	}
	jobs, err := e.App.FindRecordsByFilter("scheduled_jobs", "namespace = {:ns}", "created,id", 0, 0, dbx.Params{"ns": ns})
	if err != nil {
		return err
	}
	if jobs == nil {
		jobs = []*core.Record{}
	}
	return e.JSON(http.StatusOK, jobs)
}
func (p *Platform) saveScheduledJob(e *core.RequestEvent) error {
	var body scheduledJobRequest
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid schedule.", nil)
	}
	var saved *core.Record
	now := time.Now().UTC()
	err := e.App.RunInTransaction(func(tx core.App) error {
		ns := e.Request.PathValue("id")
		if err := scheduledNamespaceAccess(tx, ns, e.Auth.Id, true); err != nil {
			return err
		}
		id := e.Request.PathValue("job")
		if id != "" {
			var err error
			saved, err = scheduledJobInNamespace(tx, ns, id)
			if err != nil {
				return err
			}
		} else {
			c, err := tx.FindCollectionByNameOrId("scheduled_jobs")
			if err != nil {
				return err
			}
			saved = core.NewRecord(c)
			saved.Set("namespace", ns)
		}
		// Changing an in-flight job's action would break ownership and completion tracking.
		if id != "" && (saved.GetString("kind") != body.Kind || saved.GetString("target_id") != body.TargetID) {
			return e.BadRequestError("Create a new schedule to change its action or target.", nil)
		}
		name := strings.TrimSpace(body.Name)
		if name == "" || len([]rune(name)) > 60 {
			return e.BadRequestError("Enter a schedule name of 1 to 60 characters.", nil)
		}
		saved.Set("name", name)
		saved.Set("kind", body.Kind)
		saved.Set("target_id", body.TargetID)
		saved.Set("expression", strings.Join(strings.Fields(body.Expression), " "))
		timezone := strings.TrimSpace(body.Timezone)
		if timezone == "" {
			timezone = "UTC"
		}
		saved.Set("timezone", timezone)
		saved.Set("enabled", body.Enabled)
		saved.Set("run_as", e.Auth.Id)
		if len(body.Config) == 0 {
			body.Config = json.RawMessage(`{}`)
		}
		saved.Set("config", body.Config)
		next, err := nextScheduledRun(saved, now)
		if err != nil {
			return err
		}
		handler := p.scheduledHandlers[body.Kind]
		if handler == nil && !(id != "" && !body.Enabled) {
			return e.BadRequestError("Unsupported scheduled job type.", nil)
		}
		// A paused schedule can be saved even after its old target was deleted.
		if !(id != "" && !body.Enabled) {
			if err = handler.Validate(tx, saved); err != nil {
				return err
			}
		}
		saved.Set("next_run", next)
		saved.Set("last_error", "")
		saved.Set("maintenance_error", "")
		return tx.Save(saved)
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, saved)
}
func (p *Platform) deleteScheduledJob(e *core.RequestEvent) error {
	err := e.App.RunInTransaction(func(tx core.App) error {
		ns := e.Request.PathValue("id")
		if err := scheduledNamespaceAccess(tx, ns, e.Auth.Id, true); err != nil {
			return err
		}
		job, err := scheduledJobInNamespace(tx, ns, e.Request.PathValue("job"))
		if err != nil {
			return err
		}
		return tx.Delete(job)
	})
	if err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}
func (p *Platform) runScheduledJob(e *core.RequestEvent) error {
	ns := e.Request.PathValue("id")
	if err := scheduledNamespaceAccess(e.App, ns, e.Auth.Id, true); err != nil {
		return err
	}
	job, err := scheduledJobInNamespace(e.App, ns, e.Request.PathValue("job"))
	if err != nil {
		return err
	}
	// Requester authorization is checked again in the dispatch transaction.
	run, err := p.dispatchScheduledJobWithApp(e.App, job.Id, time.Now().UTC(), true, e.Auth.Id)
	if err != nil {
		return err
	}
	return e.JSON(http.StatusAccepted, run)
}
func (p *Platform) listScheduledRuns(e *core.RequestEvent) error {
	ns := e.Request.PathValue("id")
	if err := scheduledNamespaceAccess(e.App, ns, e.Auth.Id, false); err != nil {
		return err
	}
	job, err := scheduledJobInNamespace(e.App, ns, e.Request.PathValue("job"))
	if err != nil {
		return err
	}
	runs, err := e.App.FindRecordsByFilter("scheduled_job_runs", "job = {:job}", "-started_at,-id", 50, 0, dbx.Params{"job": job.Id})
	if err != nil {
		return err
	}
	if runs == nil {
		runs = []*core.Record{}
	}
	if job.GetString("kind") == "volume.export" && len(runs) > 0 {
		ids := make([]any, 0, len(runs))
		for _, run := range runs {
			ids = append(ids, run.GetString("result_id"))
		}
		backups, err := e.App.FindAllRecords("volume_backups", dbx.HashExp{"namespace": ns, "schedule_id": job.Id, "id": ids})
		if err != nil {
			return err
		}
		byID := map[string]*core.Record{}
		for _, b := range backups {
			byID[b.Id] = b
		}
		for _, run := range runs {
			if b := byID[run.GetString("result_id")]; b != nil {
				fileURL := ""
				if provider := backupProviders[b.GetString("provider")]; provider != nil {
					fileURL = provider.FileURL(b.GetString("file_id"))
				}
				run.WithCustomData(true)
				run.Set("backup", map[string]any{"filename": b.GetString("filename"), "file_id": b.GetString("file_id"), "file_url": fileURL, "bytes": b.GetInt("bytes"), "archived_bytes": b.GetInt("archived_bytes")})
			}
		}
	}
	return e.JSON(http.StatusOK, runs)
}

func (p *Platform) getScheduledJob(e *core.RequestEvent) error {
	ns := e.Request.PathValue("id")
	if err := scheduledNamespaceAccess(e.App, ns, e.Auth.Id, false); err != nil {
		return err
	}
	job, err := scheduledJobInNamespace(e.App, ns, e.Request.PathValue("job"))
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, job)
}

// The guide uses the same parser and timezone data as dispatch, without creating any work.
func (p *Platform) previewScheduledJob(e *core.RequestEvent) error {
	if err := scheduledNamespaceAccess(e.App, e.Request.PathValue("id"), e.Auth.Id, false); err != nil {
		return err
	}
	var body struct {
		Expression string `json:"expression"`
		Timezone   string `json:"timezone"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid schedule preview.", nil)
	}
	body.Timezone = strings.TrimSpace(body.Timezone)
	if body.Timezone == "" {
		body.Timezone = "UTC"
	}
	schedule, err := scheduledCron(body.Expression, body.Timezone)
	if err != nil {
		return err
	}
	next := time.Now().UTC()
	times := make([]time.Time, 0, 5)
	for range 5 {
		next = schedule.Next(next)
		if next.IsZero() {
			return e.BadRequestError("This expression has no upcoming occurrence within five years.", nil)
		}
		times = append(times, next.UTC())
	}
	return e.JSON(http.StatusOK, map[string]any{"next_runs": times, "timezone": body.Timezone})
}
