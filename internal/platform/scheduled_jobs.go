package platform

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
	"github.com/robfig/cron/v3"
)

// Handlers queue durable work in Start, observe it in Poll, and perform optional maintenance.
// Start participates in the run transaction: its effects and dispatch record commit together.
// The scheduler owns cron, permission checks, overlap prevention, history and restart recovery.
// Handlers must not perform network calls or long-running work while holding the DB transaction.
type scheduledJobHandler interface {
	Validate(core.App, *core.Record) error
	Start(core.App, *core.Record, *core.Record, time.Time) (string, error)
	Poll(core.App, *core.Record) (jobProgress, error)
}
type scheduledJobMaintainer interface {
	Maintain(core.App, *core.Record) error
}
type jobProgress struct{ Status, Message string }

func scheduledCron(expression, timezone string) (cron.Schedule, error) {
	expression = strings.Join(strings.Fields(expression), " ")
	macros := map[string]string{"@hourly": "0 * * * *", "@daily": "0 0 * * *", "@weekly": "0 0 * * 0", "@monthly": "0 0 1 * *", "@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@midnight": "0 0 * * *"}
	if expanded, ok := macros[expression]; ok {
		expression = expanded
	}
	if len(strings.Fields(expression)) != 5 || strings.Contains(expression, "=") {
		return nil, apis.NewBadRequestError("Enter a five-field cron expression (minute hour day month weekday).", nil)
	}
	if timezone != "" && timezone != "UTC" {
		return nil, apis.NewBadRequestError("Schedules use UTC only.", nil)
	}
	parsed, err := cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow).Parse(expression)
	if err != nil {
		return nil, apis.NewBadRequestError("Invalid cron expression: "+err.Error(), nil)
	}
	parsed.(*cron.SpecSchedule).Location = time.UTC
	return parsed, nil
}
func nextScheduledRun(job *core.Record, after time.Time) (time.Time, error) {
	schedule, err := scheduledCron(job.GetString("expression"), job.GetString("timezone"))
	if err != nil {
		return time.Time{}, err
	}
	next := schedule.Next(after)
	if next.IsZero() {
		return time.Time{}, apis.NewBadRequestError("This expression has no upcoming occurrence within five years.", nil)
	}
	return next.UTC(), nil
}

// scheduledPrincipal is who a schedule runs as: the user or API key that last saved it.
func scheduledPrincipal(app core.App, job *core.Record) (*core.Record, error) {
	return actingPrincipal(app, job.GetString("run_as"), job.GetString("run_as_key"))
}

func scheduledActor(app core.App, job *core.Record) error {
	actor, err := scheduledPrincipal(app, job)
	if err != nil || !principalActive(app, actor) {
		return apis.NewForbiddenError("The schedule’s execution account or API key is unavailable or disabled. Save the schedule with an approved account or an active key to resume it.", nil)
	}
	ns, err := app.FindRecordById("namespaces", job.GetString("namespace"))
	if err != nil || !canAccess(app, actor, ns, "writers") {
		return apis.NewForbiddenError("The schedule’s execution account no longer has write access. Save the schedule as a namespace writer to resume it.", nil)
	}
	return nil
}
func scheduledError(err error) string {
	var apiErr *router.ApiError
	if errors.As(err, &apiErr) {
		return apiErr.Message
	}
	return "The scheduled operation could not be completed."
}
func (p *Platform) bindScheduledJobs() {
	p.app.Cron().MustAdd("dispatchScheduledJobs", "* * * * *", func() {
		if err := p.tickScheduledJobs(time.Now().UTC()); err != nil {
			p.app.Logger().Error("dispatching scheduled jobs", "error", err)
		}
	})
	p.app.Cron().MustAdd("pruneScheduledJobRuns", "23 3 * * *", func() {
		p.scheduledMu.Lock()
		defer p.scheduledMu.Unlock()
		if p.scheduledStopped.Load() {
			return
		}
		_, err := p.app.DB().NewQuery("DELETE FROM scheduled_job_runs WHERE status != 'running' AND finished_at < {:cutoff}").Bind(dbx.Params{"cutoff": time.Now().UTC().AddDate(0, 0, -30).Format("2006-01-02 15:04:05.000Z")}).Execute()
		if err != nil {
			p.app.Logger().Error("pruning scheduled job runs", "error", err)
		}
	})
	p.app.OnTerminate().BindFunc(func(e *core.TerminateEvent) error {
		p.scheduledStopped.Store(true)
		p.scheduledMu.Lock()
		p.scheduledMu.Unlock()
		return e.Next()
	})
}

func (p *Platform) tickScheduledJobs(now time.Time) error {
	if !p.scheduledMu.TryLock() {
		return nil
	}
	defer p.scheduledMu.Unlock()
	if p.scheduledStopped.Load() {
		return nil
	}
	// Observe actual completion before deciding whether the next occurrence can start.
	running, err := p.app.FindAllRecords("scheduled_job_runs", dbx.HashExp{"status": "running"})
	if err != nil {
		return err
	}
	for _, run := range running {
		if err = p.pollScheduledRun(run.Id, now); err != nil {
			p.app.Logger().Error("polling scheduled job", "run", run.Id, "error", err)
		}
	}
	due, err := p.app.FindRecordsByFilter("scheduled_jobs", "enabled = true && next_run != '' && next_run <= {:now}", "next_run,id", 100, 0, dbx.Params{"now": now.UTC().Format("2006-01-02 15:04:05.000Z")})
	if err != nil {
		return err
	}
	for _, job := range due {
		if _, err = p.dispatchScheduledJob(job.Id, now, false); err != nil {
			p.app.Logger().Error("dispatching scheduled job", "job", job.Id, "error", err)
		}
	}
	// Retry maintenance between runs; pausing stops both new runs and maintenance.
	jobs, err := p.app.FindAllRecords("scheduled_jobs", dbx.HashExp{"enabled": true})
	if err != nil {
		return err
	}
	for _, job := range jobs {
		handler, ok := p.scheduledHandlers[job.GetString("kind")].(scheduledJobMaintainer)
		if !ok {
			continue
		}
		err = p.app.RunInTransaction(func(tx core.App) error {
			current, err := tx.FindRecordById("scheduled_jobs", job.Id)
			if err != nil {
				return err
			}
			if !current.GetBool("enabled") {
				return nil
			}
			if err = scheduledActor(tx, current); err != nil {
				return nil
			} // Never delete on a revoked account's authority.
			if actor, err := scheduledPrincipal(tx, current); err != nil || (isAPIKey(actor) && !levelCovers(actor.GetString("level"), levelDelete)) {
				return nil
			} // A key deletes old snapshots only with the Delete level.
			return handler.Maintain(tx, current)
		})
		if err != nil {
			p.app.Logger().Warn("scheduled job maintenance", "job", job.Id, "error", err)
		}
	}
	return nil
}

func (p *Platform) pollScheduledRun(id string, now time.Time) error {
	return p.app.RunInTransaction(func(tx core.App) error {
		run, err := tx.FindRecordById("scheduled_job_runs", id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if run.GetString("status") != "running" {
			return nil
		}
		handler := p.scheduledHandlers[run.GetString("kind")]
		progress := jobProgress{Status: "failed", Message: "This job type is no longer available."}
		if handler != nil {
			progress, err = handler.Poll(tx, run)
			if err != nil {
				return err
			}
		}
		if !slices.Contains([]string{"running", "succeeded", "failed"}, progress.Status) {
			return fmt.Errorf("invalid job progress %q", progress.Status)
		}
		if run.GetString("status") == progress.Status && run.GetString("message") == progress.Message {
			return nil
		}
		run.Set("status", progress.Status)
		run.Set("message", progress.Message)
		if progress.Status != "running" {
			run.Set("finished_at", now)
		}
		if err = tx.Save(run); err != nil {
			return err
		}
		job, err := tx.FindRecordById("scheduled_jobs", run.GetString("job"))
		if err != nil {
			return err
		}
		// A newer skipped/manual occurrence must not be overwritten by an older completion.
		if job.GetString("last_run_id") == run.Id {
			job.Set("last_status", progress.Status)
			job.Set("last_error", progress.Message)
			return tx.Save(job)
		}
		return nil
	})
}

// A due slot and its effect are committed together. Missed intervals coalesce into one run.
func (p *Platform) dispatchScheduledJob(id string, now time.Time, manual bool, requester ...*core.Record) (*core.Record, error) {
	return p.dispatchScheduledJobWithApp(p.app, id, now, manual, requester...)
}

func (p *Platform) dispatchScheduledJobWithApp(app core.App, id string, now time.Time, manual bool, requester ...*core.Record) (*core.Record, error) {
	if p.scheduledStopped.Load() {
		return nil, apis.NewApiError(503, "The scheduler is shutting down.", nil)
	}
	var result *core.Record
	var slot time.Time
	key := ""
	err := app.RunInTransaction(func(tx core.App) error {
		job, err := tx.FindRecordById("scheduled_jobs", id)
		if errors.Is(err, sql.ErrNoRows) {
			if !manual {
				return nil
			}
			return apis.NewNotFoundError("Schedule not found.", nil)
		}
		if err != nil {
			return err
		}
		if manual && len(requester) > 0 {
			if err = scheduledNamespaceAccess(tx, job.GetString("namespace"), requester[0], true); err != nil {
				return err
			}
		}
		if !manual && (!job.GetBool("enabled") || job.GetDateTime("next_run").IsZero() || job.GetDateTime("next_run").Time().After(now)) {
			return nil
		}
		slot = job.GetDateTime("next_run").Time()
		key = "scheduled:" + slot.UTC().Format(time.RFC3339)
		if manual {
			slot = now
			key = "manual:" + randomHex(16)
		}
		result, err = newScheduledRun(tx, job, key, slot, now)
		if err != nil {
			return err
		}
		if err = scheduledActor(tx, job); err != nil {
			finishScheduledRun(result, "failed", scheduledError(err), now)
		} else {
			active, err := tx.CountRecords("scheduled_job_runs", dbx.HashExp{"job": job.Id, "status": "running"})
			if err != nil {
				return err
			}
			if active > 0 {
				finishScheduledRun(result, "skipped", "The previous run is still in progress.", now)
			} else {
				handler := p.scheduledHandlers[job.GetString("kind")]
				if handler == nil {
					return apis.NewBadRequestError("This job type is no longer available.", nil)
				}
				if err = handler.Validate(tx, job); err != nil {
					return err
				}
				resultID, err := handler.Start(tx, job, result, now)
				if err != nil {
					return err
				}
				result.Set("result_id", resultID)
			}
		}
		if err = tx.Save(result); err != nil {
			return err
		}
		if err := automationActivity(tx, job, result); err != nil {
			return err
		}
		return advanceScheduledJob(tx, job, result, now, manual)
	})
	if err == nil || key == "" {
		return result, err
	}
	// Start failed: the first transaction rolled back all effects. Persist the failure and advance
	// the slot in a separate transaction, rather than retrying every minute and creating a burst.
	originalErr := err
	result = nil
	err = app.RunInTransaction(func(tx core.App) error {
		job, err := tx.FindRecordById("scheduled_jobs", id)
		if err != nil {
			return err
		}
		if manual && len(requester) > 0 {
			if err = scheduledNamespaceAccess(tx, job.GetString("namespace"), requester[0], true); err != nil {
				return err
			}
		}
		if !manual && (!job.GetBool("enabled") || !job.GetDateTime("next_run").Time().Equal(slot)) {
			return nil
		}
		result, err = newScheduledRun(tx, job, key, slot, now)
		if err != nil {
			return err
		}
		status := "failed"
		var apiErr *router.ApiError
		if errors.As(originalErr, &apiErr) && apiErr.Status == 503 {
			status = "skipped"
		}
		finishScheduledRun(result, status, scheduledError(originalErr), now)
		if err = tx.Save(result); err != nil {
			return err
		}
		if err := automationActivity(tx, job, result); err != nil {
			return err
		}
		return advanceScheduledJob(tx, job, result, now, manual)
	})
	if err != nil {
		return nil, err
	}
	p.app.Logger().Warn("scheduled job did not start", "job", id, "error", originalErr)
	return result, nil
}
func newScheduledRun(app core.App, job *core.Record, key string, slot, now time.Time) (*core.Record, error) {
	c, err := app.FindCollectionByNameOrId("scheduled_job_runs")
	if err != nil {
		return nil, err
	}
	run := core.NewRecord(c)
	run.Set("namespace", job.GetString("namespace"))
	run.Set("job", job.Id)
	run.Set("run_key", key)
	run.Set("scheduled_for", slot)
	run.Set("started_at", now)
	run.Set("status", "running")
	run.Set("kind", job.GetString("kind"))
	run.Set("target_id", job.GetString("target_id"))
	run.Set("config", job.Get("config"))
	// Assign an id before Start so its durable output can refer to this exact run.
	run.Id = security.RandomStringWithAlphabet(15, "abcdefghijklmnopqrstuvwxyz0123456789")
	return run, nil
}
func finishScheduledRun(run *core.Record, status, message string, now time.Time) {
	run.Set("status", status)
	run.Set("message", message)
	run.Set("finished_at", now)
}
func advanceScheduledJob(app core.App, job, run *core.Record, now time.Time, manual bool) error {
	if !manual {
		next, err := nextScheduledRun(job, now)
		if err != nil {
			return err
		}
		job.Set("next_run", next)
	}
	job.Set("last_run", now)
	job.Set("last_run_id", run.Id)
	job.Set("last_status", run.GetString("status"))
	job.Set("last_error", run.GetString("message"))
	return app.Save(job)
}
