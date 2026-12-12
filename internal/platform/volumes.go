package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
)

// Fields on volumes that only the backend and runners write.
var volumeBackendFields = []string{"runner", "desired_state", "status", "used_bytes", "last_error", "copy_from", "restore_snapshot", "snapshot_used_bytes", "live_used_bytes", "logical_bytes"}

// One mount path segment: no spaces or shell-special characters.
var mountSegmentRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

func (p *Platform) bindVolumes() {
	// Users set the name, model, size and attachment; everything else is the backend's.
	p.app.OnRecordCreateRequest("volumes").BindFunc(func(e *core.RecordRequestEvent) error {
		for _, f := range volumeBackendFields {
			e.Record.Set(f, nil)
		}
		if !e.HasSuperuserAuth() {
			if !publicPool(e.App, e.Record.GetString("pool")) {
				return e.BadRequestError("Volumes aren't available here.", validation.Errors{"pool": validation.NewError("validation_unavailable", "Volumes aren't available here.")})
			}
			if err := refuseVolumeOnEmptyBalance(e.App, e.Record.GetString("namespace")); err != nil {
				return err
			}
		}
		return e.Next()
	})
	p.app.OnRecordUpdateRequest("volumes").BindFunc(func(e *core.RecordRequestEvent) error {
		if e.Record.GetString("name") != e.Record.Original().GetString("name") {
			return e.ForbiddenError("A volume's name can't change.", nil)
		}
		for _, f := range volumeBackendFields {
			e.Record.Set(f, e.Record.Original().Get(f))
		}
		if !e.HasSuperuserAuth() && e.Record.GetInt("size_mb") < e.Record.Original().GetInt("size_mb") {
			return e.ForbiddenError("Volumes can only grow.", nil)
		}
		return e.Next()
	})

	// A new volume is placed on a runner of its model straight away; its dataset follows.
	p.app.OnRecordCreate("volumes").BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("desired_state", "present")
		e.Record.Set("status", "pending")
		if e.Record.GetString("runner") == "" {
			runner, err := runnerForVolume(e.App, e.Record.GetString("pool"))
			if err != nil {
				return validation.Errors{"pool": validation.NewError("validation_no_runner", "There's no machine available for volumes here yet.")}
			}
			e.Record.Set("runner", runner.Id)
		}
		if err := e.Next(); err != nil {
			return err
		}
		return reconcileCells(e.App, e.Record.GetString("service"))
	})

	// Attaching, detaching or moving a volume rolls the cells of the services involved.
	p.app.OnRecordUpdate("volumes").BindFunc(func(e *core.RecordEvent) error {
		before := e.Record.Original().GetString("service")
		if err := e.Next(); err != nil {
			return err
		}
		for _, id := range slices.Compact([]string{before, e.Record.GetString("service")}) {
			if err := reconcileCells(e.App, id); err != nil {
				return err
			}
		}
		return nil
	})

	p.app.OnRecordValidate("volumes").BindFunc(func(e *core.RecordEvent) error {
		if err := validateVolume(e.App, e.Record); err != nil {
			return err
		}
		if err := checkVolumeLimits(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	// Deleting a volume destroys its data, so it must be detached first, and the record goes
	// only after its runner has destroyed the dataset (see applyVolumeStatus).
	p.app.OnRecordDeleteRequest("volumes").BindFunc(func(e *core.RecordRequestEvent) error {
		immediate := false
		err := e.App.RunInTransaction(func(tx core.App) error {
			// Serialize with snapshot creation and restore requests; re-read the current attachment.
			v, err := tx.FindRecordById("volumes", e.Record.Id)
			if err != nil {
				return err
			}
			if id := v.GetString("service"); id != "" {
				name := "its service"
				if svc, err := tx.FindRecordById("services", id); err == nil {
					name = svc.GetString("name")
				}
				return apis.NewBadRequestError("Detach this volume from "+name+" first.", nil)
			}
			if names := volumePageNames(tx, v.Id); names != "" {
				return apis.NewBadRequestError("Disconnect this volume from "+names+" first.", nil)
			}
			enabledSchedules, err := tx.CountRecords("scheduled_jobs", dbx.HashExp{"kind": []any{"volume.snapshot", "volume.export"}, "target_id": v.Id, "enabled": true})
			if err != nil {
				return err
			}
			if enabledSchedules > 0 {
				return apis.NewBadRequestError("Pause or delete this volume’s recovery schedules first.", nil)
			}
			snapshots, err := tx.FindAllRecords("volume_snapshots", dbx.HashExp{"volume": v.Id})
			if err != nil {
				return err
			}
			if len(snapshots) > 0 {
				return apis.NewBadRequestError("Delete this volume’s snapshots first.", nil)
			}
			if v.GetString("runner") == "" {
				immediate = true
				return nil
			}
			v.Set("desired_state", "deleted")
			return tx.Save(v)
		})
		if err != nil {
			return err
		}
		if immediate {
			return e.Next()
		}
		return e.NoContent(204)
	})
}

// refuseVolumeOnEmptyBalance stops a user creating a volume while the namespace has no
// credits. A system namespace is not billed. Growing or attaching a volume is left alone.
func refuseVolumeOnEmptyBalance(app core.App, namespaceID string) error {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil || ns.GetString("kind") == "system" {
		return nil
	}
	if availableCredits(ns) > 0 {
		return nil
	}
	return apis.NewBadRequestError("Add credits before creating a volume.", nil)
}

// volumeShrinkMarginMB is the room a shrunk volume keeps above what it stores. The stored size
// is the runner's last report, and an app may be writing.
const volumeShrinkMarginMB = 16

// checkVolumeShrink refuses a size the volume's data wouldn't fit in. Who may shrink is decided
// by the request hook: operators only.
func checkVolumeShrink(v, orig *core.Record) error {
	if orig.GetString("status") != "ready" {
		return validation.Errors{"size_mb": validation.NewError("validation_shrink", "A volume can only be made smaller while it's ready.")}
	}
	floor := int((orig.GetInt("used_bytes")+1<<20-1)>>20) + volumeShrinkMarginMB
	if v.GetInt("size_mb") < floor {
		return validation.Errors{"size_mb": validation.NewError("validation_shrink", fmt.Sprintf("This volume needs at least %s for the data it stores.", formatMB(floor)))}
	}
	return nil
}

func validateVolume(app core.App, v *core.Record) error {
	if !v.IsNew() {
		orig := v.Original()
		for _, f := range []string{"namespace", "pool"} {
			if orig.GetString(f) != v.GetString(f) {
				return validation.Errors{f: validation.NewError("validation_immutable", "A volume can't move to another namespace or model.")}
			}
		}
		if v.GetInt("size_mb") < orig.GetInt("size_mb") {
			if err := checkVolumeShrink(v, orig); err != nil {
				return err
			}
		}
	}

	serviceID := v.GetString("service")
	if serviceID == "" {
		v.Set("mount_path", "")
		return nil
	}
	// A page's files are public, so an application's volume can't also become a website.
	if names := volumePageNames(app, v.Id); names != "" {
		return validation.Errors{"service": validation.NewError("validation_page", "This volume is connected to "+names+". Disconnect it first.")}
	}
	if v.GetString("desired_state") == "deleted" {
		return validation.Errors{"service": validation.NewError("validation_deleting", "This volume is being deleted.")}
	}
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil || svc.GetString("namespace") != v.GetString("namespace") {
		return validation.Errors{"service": validation.NewError("validation_service", "Pick a service in this volume's namespace.")}
	}
	if tier, err := app.FindRecordById("tiers", svc.GetString("tier")); err != nil || tierPool(app, tier) != v.GetString("pool") {
		return validation.Errors{"service": validation.NewError("validation_model", "The service runs on different machines than this volume.")}
	}
	if svc.GetInt("cell_count") > 1 {
		return validation.Errors{"service": validation.NewError("validation_cells", "A service with a volume runs at most one cell. Scale "+svc.GetString("name")+" to one cell first.")}
	}
	mountPath, msg := cleanMountPath(v.GetString("mount_path"))
	if msg != "" {
		return validation.Errors{"mount_path": validation.NewError("validation_mount_path", msg)}
	}
	if required := requiredMountPath(app, svc); required != "" && mountPath != required {
		return validation.Errors{"mount_path": validation.NewError("validation_mount_path", "This service's runtime mounts its volume at /srv/"+required+".")}
	}
	v.Set("mount_path", mountPath)

	// A service's volumes live together (its one cell mounts them all) and never overlap.
	others, err := app.FindAllRecords("volumes", dbx.HashExp{"service": serviceID})
	if err != nil {
		return err
	}
	for _, o := range others {
		if o.Id == v.Id {
			continue
		}
		if o.GetString("runner") != v.GetString("runner") {
			return validation.Errors{"service": validation.NewError("validation_runner", "This volume lives on a different machine than "+svc.GetString("name")+"'s other volumes.")}
		}
		if p := o.GetString("mount_path"); p == mountPath || strings.HasPrefix(mountPath, p+"/") || strings.HasPrefix(p, mountPath+"/") {
			return validation.Errors{"mount_path": validation.NewError("validation_overlap", "Overlaps the "+o.GetString("name")+" volume at /srv/"+p+".")}
		}
	}
	if svc.GetBool("compiled") && pathsOverlap(binaryUnderSrv(svc.GetString("root_dir"), svc.GetString("target_binary")), mountPath) {
		return validation.Errors{"mount_path": validation.NewError("validation_overlap", "The binary path is on a volume, so the running service wouldn't see it.")}
	}
	// The service's checkout lives on the runner its release went to: the volume must be there.
	if rel, err := app.FindRecordById("releases", svc.GetString("release")); err == nil && rel.GetString("runner") != v.GetString("runner") {
		return validation.Errors{"service": validation.NewError("validation_runner", "This volume lives on a different machine than "+svc.GetString("name")+".")}
	}
	return nil
}

// requiredMountPath is the directory a service's volume has to use, relative to /srv, when its
// runtime requires one: an application's data directory, or workerd's .wrangler state.
// Empty means the service can mount a volume anywhere under /srv.
func requiredMountPath(app core.App, svc *core.Record) string {
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		return ""
	}
	raw := strings.TrimSpace(rt.GetString("required_mount_path"))
	if raw == "" {
		return ""
	}
	cleaned, msg := cleanMountPath(raw)
	if msg != "" {
		return ""
	}
	return cleaned
}

// cleanMountPath normalizes a mount path relative to /srv and explains what's wrong with it.
func cleanMountPath(p string) (string, string) {
	p = strings.TrimPrefix(strings.TrimSpace(p), "/srv/")
	p = strings.Trim(p, "/")
	if p == "" {
		return "", "Choose a directory inside your repository, for example uploads."
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" {
			continue // a doubled slash; path.Clean below removes it
		}
		if seg == "." || seg == ".." {
			return "", "Use a path without . or .. segments."
		}
		if seg == ".git" {
			return "", "A volume can't be mounted in .git."
		}
		if !mountSegmentRe.MatchString(seg) {
			return "", "Use letters, digits, dots, dashes and underscores, separated by slashes."
		}
	}
	return path.Clean(p), ""
}

// runnerForVolume picks the fresh, ready runner in a pool with the fewest volumes.
func runnerForVolume(app core.App, poolID string) (*core.Record, error) {
	runners, err := app.FindAllRecords("runners", dbx.HashExp{"pool": poolID, "status": "ready"})
	if err != nil {
		return nil, err
	}
	var best *core.Record
	bestCount := int64(-1)
	for _, r := range runners {
		if !fresh(r) {
			continue
		}
		n, _ := app.CountRecords("volumes", dbx.HashExp{"runner": r.Id})
		if best == nil || n < bestCount {
			best, bestCount = r, n
		}
	}
	if best == nil {
		return nil, errNoRunner
	}
	return best, nil
}

// mount is one volume in a cell, as recorded on the cell when it's created.
type mount struct {
	Volume string `json:"volume"`
	Path   string `json:"path"`
}

// serviceMounts lists the volumes attached to a service, by path.
func serviceMounts(app core.App, serviceID string) ([]mount, error) {
	vols, err := app.FindAllRecords("volumes", dbx.HashExp{"service": serviceID, "desired_state": "present"})
	if err != nil {
		return nil, err
	}
	mounts := []mount{}
	for _, v := range vols {
		mounts = append(mounts, mount{Volume: v.Id, Path: v.GetString("mount_path")})
	}
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Path < mounts[j].Path })
	return mounts, nil
}

// cellMounts reads the mounts a cell was created with; cells from before volumes have none.
func cellMounts(c *core.Record) []mount {
	mounts := []mount{}
	_ = decodeField(c, "mounts", &mounts)
	return mounts
}

func sameMounts(a, b []mount) bool {
	return slices.Equal(a, b)
}

// volumeRunner is the runner a service's volumes live on, or nil.
func volumeRunner(app core.App, serviceID string) (*core.Record, error) {
	v, err := app.FindFirstRecordByFilter("volumes", "service = {:s} && desired_state = 'present'", dbx.Params{"s": serviceID})
	if err != nil {
		return nil, nil
	}
	r, err := app.FindRecordById("runners", v.GetString("runner"))
	if err != nil {
		return nil, errors.New("the service's volumes have no machine")
	}
	return r, nil
}

// applyVolumeStatus writes a volume report. Destroyed deletes a volume the
// backend already marked deleted, once the runner says the dataset is gone.
func applyVolumeStatus(ctx context.Context, app core.App, v *core.Record, s api.VolumeStatus) error {
	return app.RunInTransaction(func(tx core.App) error {
		current, err := tx.FindRecordById("volumes", v.Id)
		if err != nil {
			return err
		}
		return applyVolumeStatusRecord(ctx, tx, current, s)
	})
}
func applyVolumeStatusRecord(ctx context.Context, app core.App, v *core.Record, s api.VolumeStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !slices.Contains([]string{"ready", "failed"}, s.Status) && !s.Destroyed {
		return apis.NewBadRequestError("Invalid status.", nil)
	}
	if s.Destroyed {
		if v.GetString("desired_state") != "deleted" {
			return apis.NewBadRequestError("This volume wasn't deleted.", nil)
		}
		return app.Delete(v)
	}
	copied := v.GetString("copy_from") != "" && v.GetString("status") != "ready" && s.Status == "ready"
	v.Set("status", s.Status)
	v.Set("used_bytes", s.UsedBytes)
	v.Set("snapshot_used_bytes", s.SnapshotUsedBytes)
	v.Set("live_used_bytes", s.LiveUsedBytes)
	// A runner without logical sizes reports 0; keep the last known value.
	if s.LogicalBytes > 0 {
		v.Set("logical_bytes", s.LogicalBytes)
	}
	if err := applyVolumeSnapshotStatuses(app, v, s.Snapshots); err != nil {
		return err
	}
	v.Set("last_error", s.Error)
	if err := app.Save(v); err != nil {
		return err
	}
	// A copied volume holds its files now, so its service can start.
	if copied {
		return reconcileCells(app, v.GetString("service"))
	}
	return nil
}

// mountsJSON is a cell's mounts as stored on its record.
func mountsJSON(m []mount) string {
	b, _ := json.Marshal(m)
	return string(b)
}

// volumesInUseElsewhere reports whether a cell of another service still has one of these
// volumes, mounted or on its way out.
func volumesInUseElsewhere(app core.App, serviceID string, mounts []mount) (bool, error) {
	for _, m := range mounts {
		cells, err := app.FindAllRecords("cells", dbx.NewExp("service != {:s} AND mounts LIKE {:v}", dbx.Params{"s": serviceID, "v": "%" + m.Volume + "%"}))
		if err != nil {
			return false, err
		}
		for _, c := range cells {
			for _, cm := range cellMounts(c) {
				if cm.Volume == m.Volume {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

// volumePageNames names the pages serving a volume, for messages: "page blog", "pages blog
// and docs", "pages blog, docs and shop". Empty when no page serves it.
func volumePageNames(app core.App, volumeID string) string {
	pages, err := app.FindRecordsByFilter("pages", "volume = {:v}", "name", 0, 0, dbx.Params{"v": volumeID})
	if err != nil || len(pages) == 0 {
		return ""
	}
	names := make([]string, len(pages))
	for i, page := range pages {
		names[i] = page.GetString("name")
	}
	if len(names) == 1 {
		return "page " + names[0]
	}
	return "pages " + strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
