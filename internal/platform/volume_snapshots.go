package platform

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func (p *Platform) bindVolumeSnapshots(se *core.ServeEvent) {
	r, vol := newRoutes(se), volumePath("id")
	r.GET("/api/volumes/{id}/snapshots", p.listVolumeSnapshots, readAccess(vol))
	r.POST("/api/volumes/{id}/snapshots", requireApproved(p.createVolumeSnapshot), writeAccess(vol).logs("snapshot.requested")).Bind(apis.BodyLimit(16 << 10))
	r.DELETE("/api/volumes/{id}/snapshots/{snapshot}", requireApproved(p.deleteVolumeSnapshot), deleteAccess(vol).logs("snapshot.deletion_requested"))
	r.POST("/api/volumes/{id}/snapshots/{snapshot}/restore", requireApproved(p.restoreVolumeSnapshot), writeAccess(vol).logs("snapshot.restore_requested")).Bind(apis.BodyLimit(16 << 10))
}

func snapshotVolumeAccess(app core.App, id string, auth *core.Record, write bool) (*core.Record, error) {
	v, err := app.FindRecordById("volumes", id)
	if err != nil {
		return nil, apis.NewNotFoundError("Volume not found.", nil)
	}
	ns, err := app.FindRecordById("namespaces", v.GetString("namespace"))
	if err != nil {
		return nil, apis.NewNotFoundError("Volume not found.", nil)
	}
	field := "readers"
	if write {
		field = "writers"
	}
	if !canAccess(app, auth, ns, field) {
		return nil, apis.NewNotFoundError("Volume not found.", nil)
	}
	return v, nil
}
func readyForSnapshot(v *core.Record) error {
	if v.GetString("status") != "ready" || v.GetString("desired_state") == "deleted" {
		return apis.NewBadRequestError("This volume isn't ready for snapshots.", nil)
	}
	return nil
}
func findVolumeSnapshot(app core.App, v *core.Record, id string) (*core.Record, error) {
	s, err := app.FindRecordById("volume_snapshots", id)
	if err != nil || s.GetString("volume") != v.Id || s.GetString("runner") != v.GetString("runner") {
		return nil, apis.NewNotFoundError("Snapshot not found.", nil)
	}
	return s, nil
}
func (p *Platform) listVolumeSnapshots(e *core.RequestEvent) error {
	v, err := snapshotVolumeAccess(e.App, e.Request.PathValue("id"), e.Auth, false)
	if err != nil {
		return err
	}
	items, err := e.App.FindRecordsByFilter("volume_snapshots", "volume = {:v} && temporary = false", "-created", 0, 0, dbx.Params{"v": v.Id})
	if err != nil {
		return err
	}
	if items == nil {
		items = []*core.Record{}
	}
	disk, s3 := StoragePrices(e.App)
	price := disk
	if v.GetBool("s3") {
		price = s3
	}
	return e.JSON(http.StatusOK, map[string]any{"items": items, "supported": p.runnerCan(v.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS), "snapshot_used_bytes": v.GetInt("snapshot_used_bytes"), "live_used_bytes": v.GetInt("live_used_bytes"), "estimated_monthly_usd": math.Ceil(float64(v.GetInt("snapshot_used_bytes"))/mebibyte) * price * 720 / 1e9})
}
func (p *Platform) createVolumeSnapshot(e *core.RequestEvent) error {
	var body struct {
		Name string `json:"name"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid snapshot.", nil)
	}
	var snapshot *core.Record
	err := e.App.RunInTransaction(func(tx core.App) error {
		var err error
		snapshot, err = p.queueVolumeSnapshot(tx, e.Request.PathValue("id"), e.Auth, body.Name, "", "", time.Now().UTC())
		return err
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusAccepted, snapshot)
}
func (p *Platform) deleteVolumeSnapshot(e *core.RequestEvent) error {
	err := e.App.RunInTransaction(func(tx core.App) error {
		v, err := snapshotVolumeAccess(tx, e.Request.PathValue("id"), e.Auth, true)
		if err != nil {
			return err
		}
		s, err := findVolumeSnapshot(tx, v, e.Request.PathValue("snapshot"))
		if err != nil {
			return err
		}
		return queueVolumeSnapshotDeletion(tx, s)
	})
	if err != nil {
		return err
	}
	return e.NoContent(http.StatusAccepted)
}
func (p *Platform) restoreVolumeSnapshot(e *core.RequestEvent) error {
	var body struct {
		Name   string `json:"name"`
		SizeMB int    `json:"size_mb"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid restore.", nil)
	}
	var restored *core.Record
	err := e.App.RunInTransaction(func(tx core.App) error {
		v, err := snapshotVolumeAccess(tx, e.Request.PathValue("id"), e.Auth, true)
		if err != nil {
			return err
		}
		if !p.runnerCan(v.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS) {
			return apis.NewApiError(http.StatusServiceUnavailable, "The volume runner must be connected and support snapshots.", nil)
		}
		if err = readyForSnapshot(v); err != nil {
			return err
		}
		if err = refuseVolumeOnEmptyBalance(tx, v.GetString("namespace")); err != nil {
			return err
		}
		if err = checkVolumeOverdrawn(tx, v, "restore"); err != nil {
			return err
		}
		s, err := findVolumeSnapshot(tx, v, e.Request.PathValue("snapshot"))
		if err != nil {
			return err
		}
		if s.GetString("status") != "ready" || s.GetString("desired_state") != "present" {
			return apis.NewBadRequestError("This snapshot isn't ready to restore.", nil)
		}
		if body.SizeMB < s.GetInt("size_mb") {
			return apis.NewBadRequestError(fmt.Sprintf("Choose at least %d MB for this restore.", s.GetInt("size_mb")), nil)
		}
		c, err := tx.FindCollectionByNameOrId("volumes")
		if err != nil {
			return err
		}
		restored = core.NewRecord(c)
		restored.Set("namespace", v.GetString("namespace"))
		restored.Set("pool", v.GetString("pool"))
		restored.Set("runner", v.GetString("runner"))
		restored.Set("name", strings.TrimSpace(body.Name))
		restored.Set("size_mb", body.SizeMB)
		restored.Set("copy_from", v.Id)
		restored.Set("restore_snapshot", s.Id)
		return tx.Save(restored)
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusAccepted, restored)
}

func applyVolumeSnapshotStatuses(app core.App, v *core.Record, statuses []api.VolumeSnapshotStatus) error {
	for _, state := range statuses {
		s, err := app.FindRecordById("volume_snapshots", state.ID)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		} // A retried acknowledgement after deletion.
		if err != nil {
			return err
		}
		if s.GetString("volume") != v.Id || s.GetString("runner") != v.GetString("runner") {
			return apis.NewBadRequestError("Snapshot isn't assigned to this volume.", nil)
		}
		if state.Status == "destroyed" {
			if s.GetString("desired_state") != "deleted" {
				return apis.NewBadRequestError("This snapshot wasn't deleted.", nil)
			}
			if err = app.Delete(s); err != nil {
				return err
			}
			continue
		}
		if !slices.Contains([]string{"ready", "failed"}, state.Status) || state.UniqueBytes < 0 || state.ReferencedBytes < 0 {
			return apis.NewBadRequestError("Invalid snapshot status.", nil)
		}
		if state.Status == "ready" {
			s.Set("captured", true)
		}
		s.Set("status", state.Status)
		s.Set("last_error", state.Error)
		s.Set("referenced_bytes", state.ReferencedBytes)
		s.Set("unique_bytes", state.UniqueBytes)
		if err = app.Save(s); err != nil {
			return err
		}
		if err = applyBackupStatus(app, s, state.Backup); err != nil {
			return err
		}
	}
	return nil
}

// A previously captured snapshot must never be silently recreated at a later point in time.
func snapshotCreationState(s *core.Record) string {
	if s.GetBool("captured") {
		return "ready"
	}
	return s.GetString("status")
}

// Both manual and scheduled snapshots use the same authorization and placement checks.
func (p *Platform) queueVolumeSnapshot(app core.App, volume string, actor *core.Record, name, schedule, run string, now time.Time) (*core.Record, error) {
	v, err := snapshotVolumeAccess(app, volume, actor, true)
	if err != nil {
		return nil, err
	}
	if !p.runnerCan(v.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS) {
		return nil, apis.NewApiError(http.StatusServiceUnavailable, "The volume runner must be connected and support snapshots.", nil)
	}
	if err = readyForSnapshot(v); err != nil {
		return nil, err
	}
	if err = checkVolumeOverdrawn(app, v, "snapshot"); err != nil {
		return nil, err
	}
	c, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return nil, err
	}
	s := core.NewRecord(c)
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Snapshot " + now.UTC().Format("2006-01-02 15:04:05 UTC")
	}
	s.Set("namespace", v.GetString("namespace"))
	s.Set("volume", v.Id)
	s.Set("runner", v.GetString("runner"))
	s.Set("created_by", principalUserID(actor))
	s.Set("name", name)
	s.Set("desired_state", "present")
	s.Set("status", "pending")
	s.Set("size_mb", v.GetInt("size_mb"))
	s.Set("schedule_id", schedule)
	s.Set("scheduled_run", run)
	if err = app.Save(s); err != nil {
		return nil, err
	}
	return s, nil
}
func queueVolumeSnapshotDeletion(app core.App, s *core.Record) error {
	active, err := app.CountRecords("volume_backups", dbx.HashExp{"snapshot": s.Id, "status": []any{"pending", "running"}})
	if err != nil {
		return err
	}
	if active > 0 {
		return apis.NewBadRequestError("Wait for the off-host backup to finish before deleting this snapshot.", nil)
	}
	restores, err := app.FindAllRecords("volumes", dbx.HashExp{"restore_snapshot": s.Id})
	if err != nil {
		return err
	}
	for _, r := range restores {
		if r.GetString("status") != "ready" {
			return apis.NewBadRequestError("Wait for restores to finish, or delete the unfinished restored volumes first.", nil)
		}
	}
	s.Set("desired_state", "deleted")
	s.Set("last_error", "")
	return app.Save(s)
}
