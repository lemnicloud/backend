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
	se.Router.GET("/api/volumes/{id}/snapshots", p.listVolumeSnapshots).Bind(apis.RequireAuth("users"))
	se.Router.POST("/api/volumes/{id}/snapshots", requireApproved(p.createVolumeSnapshot)).Bind(apis.RequireAuth("users"), apis.BodyLimit(16<<10))
	se.Router.DELETE("/api/volumes/{id}/snapshots/{snapshot}", requireApproved(p.deleteVolumeSnapshot)).Bind(apis.RequireAuth("users"))
	se.Router.POST("/api/volumes/{id}/snapshots/{snapshot}/restore", requireApproved(p.restoreVolumeSnapshot)).Bind(apis.RequireAuth("users"), apis.BodyLimit(16<<10))
}

func snapshotVolumeAccess(app core.App, id, user string, write bool) (*core.Record, error) {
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
	if !slices.Contains(ns.GetStringSlice(field), user) {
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
	v, err := snapshotVolumeAccess(e.App, e.Request.PathValue("id"), e.Auth.Id, false)
	if err != nil {
		return err
	}
	items, err := e.App.FindRecordsByFilter("volume_snapshots", "volume = {:v}", "-created", 0, 0, dbx.Params{"v": v.Id})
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
		v, err := snapshotVolumeAccess(tx, e.Request.PathValue("id"), e.Auth.Id, true)
		if err != nil {
			return err
		}
		if !p.runnerCan(v.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS) {
			return apis.NewApiError(http.StatusServiceUnavailable, "The volume runner must be connected and support snapshots.", nil)
		}
		if err = readyForSnapshot(v); err != nil {
			return err
		}
		if err = checkVolumeOverdrawn(tx, v, "snapshot"); err != nil {
			return err
		}
		c, err := tx.FindCollectionByNameOrId("volume_snapshots")
		if err != nil {
			return err
		}
		snapshot = core.NewRecord(c)
		name := strings.TrimSpace(body.Name)
		if name == "" {
			name = "Snapshot " + time.Now().UTC().Format("2006-01-02 15:04:05 UTC")
		}
		snapshot.Set("namespace", v.GetString("namespace"))
		snapshot.Set("volume", v.Id)
		snapshot.Set("runner", v.GetString("runner"))
		snapshot.Set("created_by", e.Auth.Id)
		snapshot.Set("name", name)
		snapshot.Set("desired_state", "present")
		snapshot.Set("status", "pending")
		snapshot.Set("size_mb", v.GetInt("size_mb"))
		return tx.Save(snapshot)
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusAccepted, snapshot)
}
func (p *Platform) deleteVolumeSnapshot(e *core.RequestEvent) error {
	err := e.App.RunInTransaction(func(tx core.App) error {
		v, err := snapshotVolumeAccess(tx, e.Request.PathValue("id"), e.Auth.Id, true)
		if err != nil {
			return err
		}
		s, err := findVolumeSnapshot(tx, v, e.Request.PathValue("snapshot"))
		if err != nil {
			return err
		}
		// Keep a source snapshot until all independent copies have finished or been deleted.
		restores, err := tx.FindAllRecords("volumes", dbx.HashExp{"restore_snapshot": s.Id})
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
		return tx.Save(s)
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
		v, err := snapshotVolumeAccess(tx, e.Request.PathValue("id"), e.Auth.Id, true)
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
