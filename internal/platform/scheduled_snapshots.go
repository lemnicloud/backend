package platform

import (
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

type snapshotJobHandler struct{ p *Platform }
type snapshotJobConfig struct {
	KeepLast int `json:"keep_last"`
}

func snapshotJobSettings(job *core.Record) (snapshotJobConfig, error) {
	var config snapshotJobConfig
	if err := job.UnmarshalJSONField("config", &config); err != nil {
		return config, apis.NewBadRequestError("Invalid snapshot schedule configuration.", nil)
	}
	if config.KeepLast < 0 || config.KeepLast > 10000 {
		return config, apis.NewBadRequestError("Keep between 1 and 10000 snapshots, or use 0 to keep all.", nil)
	}
	return config, nil
}
func (h snapshotJobHandler) Validate(app core.App, job *core.Record) error {
	v, err := app.FindRecordById("volumes", job.GetString("target_id"))
	if err != nil || v.GetString("namespace") != job.GetString("namespace") {
		return apis.NewNotFoundError("Volume not found in this namespace.", nil)
	}
	if v.GetString("desired_state") == "deleted" {
		return apis.NewBadRequestError("This volume is being deleted.", nil)
	}
	_, err = snapshotJobSettings(job)
	return err
}
func (h snapshotJobHandler) Start(app core.App, job, run *core.Record, now time.Time) (string, error) {
	name := fmt.Sprintf("%s · %s", job.GetString("name"), now.UTC().Format("2006-01-02 15:04:05 UTC"))
	actor, err := scheduledPrincipal(app, job)
	if err != nil {
		return "", apis.NewForbiddenError("The schedule’s execution account or API key is unavailable.", nil)
	}
	s, err := h.p.queueVolumeSnapshot(app, job.GetString("target_id"), actor, name, job.Id, run.Id, now)
	if err != nil {
		return "", err
	}
	return s.Id, nil
}
func (h snapshotJobHandler) Poll(app core.App, run *core.Record) (jobProgress, error) {
	s, err := app.FindRecordById("volume_snapshots", run.GetString("result_id"))
	if errors.Is(err, sql.ErrNoRows) {
		return jobProgress{Status: "failed", Message: "The snapshot was deleted before its completion was recorded."}, nil
	}
	if err != nil {
		return jobProgress{}, err
	}
	if s.GetString("scheduled_run") != run.Id || s.GetString("schedule_id") != run.GetString("job") || s.GetString("namespace") != run.GetString("namespace") {
		return jobProgress{}, fmt.Errorf("snapshot output does not belong to scheduled run %s", run.Id)
	}
	if s.GetString("desired_state") == "deleted" {
		return jobProgress{Status: "failed", Message: "The snapshot is being deleted."}, nil
	}
	if s.GetString("status") == "ready" {
		return jobProgress{Status: "succeeded"}, nil
	}
	// The runner retries snapshot preparation. Keep the run active so a slow/offline runner
	// cannot accumulate overlapping scheduled captures. Transient errors remain visible.
	return jobProgress{Status: "running", Message: s.GetString("last_error")}, nil
}
func (h snapshotJobHandler) Maintain(app core.App, job *core.Record) error {
	return app.RunInTransaction(func(tx core.App) error { return h.maintain(tx, job) })
}

func (h snapshotJobHandler) maintain(app core.App, job *core.Record) error {
	config, err := snapshotJobSettings(job)
	if err != nil {
		return err
	}
	message := ""
	removed := []string{}
	if config.KeepLast > 0 {
		snapshots, err := app.FindRecordsByFilter("volume_snapshots", "schedule_id = {:job} && namespace = {:ns} && volume = {:volume} && status = 'ready' && desired_state = 'present'", "-created,-id", 0, 0, dbx.Params{"job": job.Id, "ns": job.GetString("namespace"), "volume": job.GetString("target_id")})
		if err != nil {
			return err
		}
		for i := config.KeepLast; i < len(snapshots); i++ {
			if err = queueVolumeSnapshotDeletion(app, snapshots[i]); err != nil {
				var apiErr *router.ApiError
				if errors.As(err, &apiErr) && apiErr.Status == 400 {
					message = "Some older snapshots are in use by restores. Retention will retry."
					continue
				}
				return err
			}
			removed = append(removed, snapshots[i].Id)
		}
	}
	if len(removed) > 0 {
		if err := writeActivity(app, activityEvent{Namespace: job.GetString("namespace"), Source: "schedule", OperationKey: job.Id + ":retention:" + fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(removed, ",")))), Action: "scheduled_job.retention_requested", ActorKind: "schedule", ActorID: job.Id, ActorLabel: activityLabel(job), ResourceType: "scheduled_job", ResourceID: job.Id, ResourceName: activityLabel(job), Result: "accepted", Details: map[string]any{"count": len(removed), "snapshot_ids": removed[:min(20, len(removed))]}}); err != nil {
			return err
		}
	}
	if job.GetString("maintenance_error") != message {
		job.Set("maintenance_error", message)
		return app.Save(job)
	}
	return nil
}
