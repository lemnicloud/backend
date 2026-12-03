package platform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/migrations"
)

// The runner jail subnets: one /24 per runner out of 100.96.0.0/11, split into a /31 per cell.
const maxRunnerSubnets = 8192

// HashToken is how join tokens are stored; the plain token is only shown once, at creation.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// enrollRunner exchanges a one-use join token for runner credentials.
// The caller supplies the app it wants the write to land on.
func enrollRunner(ctx context.Context, app core.App, req api.RegisterRequest) (api.RegisterResponse, error) {
	if err := ctx.Err(); err != nil {
		return api.RegisterResponse{}, err
	}
	if req.Token == "" || !migrations.DNSLabelRe.MatchString(req.Name) || req.MachineArch == "" {
		return api.RegisterResponse{}, apis.NewBadRequestError("A token, a valid runner name and the machine architecture are required.", nil)
	}

	var resp api.RegisterResponse
	err := app.RunInTransaction(func(txApp core.App) error {
		token, err := txApp.FindFirstRecordByData("pool_join_tokens", "token_hash", HashToken(req.Token))
		if err != nil || token.GetString("used_by") != "" {
			return apis.NewUnauthorizedError("Unknown or used join token.", nil)
		}
		if exp := token.GetDateTime("expires_at"); !exp.IsZero() && exp.Time().Before(time.Now()) {
			return apis.NewUnauthorizedError("Expired join token.", nil)
		}
		pool, err := txApp.FindRecordById("runner_pools", token.GetString("pool"))
		if err != nil {
			return err
		}
		// A pool is one architecture: a service's binary has to run on every runner its cells
		// can land on. The first runner sets it; the rest must match.
		if other, err := txApp.FindFirstRecordByFilter("runners", "pool = {:p} && machine_arch != {:a}",
			dbx.Params{"p": pool.Id, "a": req.MachineArch}); err == nil {
			return apis.NewBadRequestError(fmt.Sprintf("This pool's runners are %s; the runner reported %s.", other.GetString("machine_arch"), req.MachineArch), nil)
		}
		subnet, err := nextJailSubnet(txApp)
		if err != nil {
			return err
		}

		col, err := txApp.FindCollectionByNameOrId("runners")
		if err != nil {
			return err
		}
		secret := randomHex(32)
		r := core.NewRecord(col)
		r.Set("name", req.Name)
		r.SetPassword(secret)
		r.Set("pool", pool.Id)
		r.Set("status", "registering")
		r.Set("machine_arch", req.MachineArch)
		r.Set("osversion", req.OSVersion)
		r.Set("cpu_count", req.CPUCount)
		r.Set("memory_bytes", req.MemoryBytes)
		r.Set("private_address", req.PrivateAddress)
		r.Set("jail_subnet", subnet)
		// Runners are dedicated machines: everything they have, times the pool's overcommit.
		r.Set("allocatable_cpu", float64(req.CPUCount)*pool.GetFloat("cpu_overcommit"))
		r.Set("allocatable_memory", int64(float64(req.MemoryBytes)*pool.GetFloat("memory_overcommit")))
		if err := txApp.Save(r); err != nil {
			return apis.NewBadRequestError("Could not register the runner (is the name taken?).", err)
		}

		token.Set("used_by", r.Id)
		if err := txApp.Save(token); err != nil {
			return err
		}
		resp = api.RegisterResponse{RunnerID: r.Id, Name: req.Name, Secret: secret, PoolID: pool.Id}
		return nil
	})
	return resp, err
}

func nextJailSubnet(app core.App) (string, error) {
	runners, err := app.FindAllRecords("runners")
	if err != nil {
		return "", err
	}
	used := make([]string, 0, len(runners))
	for _, r := range runners {
		used = append(used, r.GetString("jail_subnet"))
	}
	for n := 1; n < maxRunnerSubnets; n++ {
		s := fmt.Sprintf("100.%d.%d.0/24", 96+n/256, n%256)
		if !slices.Contains(used, s) {
			return s, nil
		}
	}
	return "", fmt.Errorf("no jail subnets left")
}

// applyHeartbeat records liveness, the applied revision, and repository usage.
// It returns the backend's current revision. Transport connectivity is not applied state.
func applyHeartbeat(ctx context.Context, app core.App, runner *core.Record, hb api.Heartbeat) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	runner.Set("last_heartbeat", types.NowDateTime())
	runner.Set("applied_revision", hb.AppliedRevision)
	if hb.RepoUsage != nil {
		runner.Set("repo_usage", hb.RepoUsage)
	}
	if runner.GetString("status") == "registering" || runner.GetString("status") == "dead" {
		runner.Set("status", "ready")
	}
	if err := app.Save(runner); err != nil {
		return 0, err
	}
	rev, _ := CurrentRevision(app)
	return rev, nil
}

// recordOwnedBy loads a record assigned to runnerID, or fails.
func recordOwnedBy(app core.App, runnerID, collection, id, field string) (*core.Record, error) {
	r, err := app.FindRecordById(collection, id)
	if err != nil || r.GetString(field) != runnerID {
		return nil, apis.NewNotFoundError("Not found.", nil)
	}
	return r, nil
}

var cellStates = []string{"pending", "starting", "running", "stopping", "stopped", "failed"}

// applyCellStatus writes a cell report and runs the follow-up reconciliation.
func applyCellStatus(ctx context.Context, app core.App, cell *core.Record, s api.CellStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !slices.Contains(cellStates, s.ActualState) {
		return apis.NewBadRequestError("Invalid status.", nil)
	}
	return app.RunInTransaction(func(tx core.App) error {
		current, err := tx.FindRecordById("cells", cell.Id)
		if err != nil {
			return err
		}
		return applyCurrentCellStatus(tx, current, s)
	})
}
func applyCurrentCellStatus(app core.App, cell *core.Record, s api.CellStatus) error {
	cell.Set("actual_state", s.ActualState)
	cell.Set("ip", s.IP)
	cell.Set("restarts", s.Restarts)
	cell.Set("last_exit_reason", s.LastExitReason)
	if s.Ready && cell.GetDateTime("ready_at").IsZero() {
		cell.Set("ready_at", types.NowDateTime())
	} else if !s.Ready {
		cell.Set("ready_at", nil)
	}
	if err := app.Save(cell); err != nil {
		return err
	}
	serviceID := cell.GetString("service")
	if cell.GetString("desired_state") == "running" && (s.Ready || s.ActualState == "failed") {
		svc, err := app.FindRecordById("services", serviceID)
		if err != nil {
			return err
		}
		if svc.GetString("release") == cell.GetString("release") && !svc.GetDateTime("waking_since").IsZero() {
			if s.ActualState == "failed" {
				if err := retireOnDemand(app, serviceID); err != nil {
					return err
				}
			} else if err := setWakeTime(app, serviceID, ""); err != nil {
				return err
			}
		}
	}
	// A stopped cell the service no longer wants is removed once its runner says so.
	if cell.GetString("desired_state") == "stopped" && s.ActualState == "stopped" {
		if err := app.Delete(cell); err != nil {
			return err
		}
		if err := retireReleaseDatasets(app, serviceID); err != nil {
			return err
		}
	}
	// A cell that became healthy may let an old cell in its slot retire.
	if err := reconcileCells(app, serviceID); err != nil {
		return err
	}
	if err := updateDeployments(app, serviceID); err != nil {
		app.Logger().Error("updating deployments", "error", err)
	}
	return nil
}

// applyReleaseStatus writes a checkout report. An empty status with DatasetGone
// only marks the dataset gone and leaves the release status as it was.
func applyReleaseStatus(ctx context.Context, app core.App, rel *core.Record, s api.ReleaseStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.DatasetGone && s.Status == "" {
		rel.Set("dataset", "gone")
		return app.Save(rel)
	}
	if !slices.Contains([]string{"checking_out", "building", "ready", "failed"}, s.Status) {
		return apis.NewBadRequestError("Invalid status.", nil)
	}
	if err := noteFamilyRefs(app, rel, s); err != nil {
		return err
	}
	startedBuilding := s.Status == "building" && rel.GetString("status") != "building"
	rel.Set("status", s.Status)
	rel.Set("error", s.Error)
	if s.CommitSHA != "" {
		rel.Set("commit_sha", s.CommitSHA)
	}
	// A pinned release runs the pushed commit or nothing, whatever the runner checked out.
	if commit := pinnedCommit(rel); commit != "" && s.Status != "failed" && (s.CommitSHA != "" || s.Status == "ready") && rel.GetString("commit_sha") != commit {
		rel.Set("status", "failed")
		rel.Set("error", "The checked-out commit doesn't match the pushed commit.")
		s.Status = "failed"
	}
	reused := false
	if s.Status == "ready" && s.DatasetGone {
		if reuseReadyRelease(app, rel) {
			reused = true
		} else {
			rel.Set("status", "failed")
			rel.Set("error", "The existing build couldn't be reused. Deploy again.")
			s.Status = "failed"
		}
	}
	if s.Status == "ready" {
		rel.Set("checked_out_at", types.NowDateTime())
	}
	if s.DatasetGone && !reused {
		rel.Set("dataset", "gone")
	}
	if err := app.Save(rel); err != nil {
		return err
	}
	if s.Status == "failed" {
		if err := retireReleaseDatasets(app, rel.GetString("service")); err != nil {
			return err
		}
	}
	if startedBuilding {
		deps, _ := app.FindAllRecords("deployments", dbx.HashExp{"release": rel.Id, "status": "checking_out"})
		for _, dep := range deps {
			dep.Set("status", "building")
			addEvent(dep, "Checked out "+short(s.CommitSHA)+"; building")
			_ = app.Save(dep)
		}
	}
	if s.Status == "ready" {
		// The service's cells now roll onto this release.
		if automatic, err := activateRuntimeUpgrade(app, rel); err != nil {
			return err
		} else if !automatic {
			if err := setRelease(app, rel.GetString("service"), rel); err != nil {
				return err
			}
		}
	}
	if err := updateDeployments(app, rel.GetString("service")); err != nil {
		app.Logger().Error("updating deployments", "error", err)
	}
	return nil
}

// RuntimeVersionStatus is what the building runner reports about a runtime version.
type RuntimeVersionStatus struct {
	Status         string   `json:"status"`
	FreeBSDVersion string   `json:"freebsd_version"`
	OSVersion      int      `json:"osversion"`
	Packages       []string `json:"packages"`
	SizeBytes      int64    `json:"size_bytes"`
	// TotalBytes is the template's referenced size, including the parent it clones.
	TotalBytes int64 `json:"total_bytes"`
	// ParentVersion is the runtime version this build cloned.
	ParentVersion string         `json:"parent_version"`
	Audit         map[string]any `json:"audit"`
	// Set once the runner has destroyed a retired version's dataset.
	Destroyed bool `json:"destroyed"`
}

// loadPoolRuntimeVersion returns a runtime version in the runner's pool.
// The runner that first claimed a build is the only one allowed to report it.
func loadPoolRuntimeVersion(app core.App, runner *core.Record, id string) (*core.Record, error) {
	v, err := app.FindRecordById("runtime_versions", id)
	if err != nil || v.GetString("pool") != runner.GetString("pool") {
		return nil, apis.NewNotFoundError("Not found.", nil)
	}
	if builder := v.GetString("built_by"); builder != "" && builder != runner.Id {
		return nil, apis.NewForbiddenError("Another runner is building this version.", nil)
	}
	return v, nil
}

// applyRuntimeVersionStatus writes a runtime build report.
// Destroyed deletes a retired version. Ready fills the build record.
func applyRuntimeVersionStatus(ctx context.Context, app core.App, runnerID string, v *core.Record, s RuntimeVersionStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	// The dataset is gone: drop the record. Old releases just lose the relation.
	if s.Destroyed {
		if v.GetString("status") != "retired" {
			return apis.NewBadRequestError("This runtime version wasn't retired.", nil)
		}
		return app.Delete(v)
	}
	if !slices.Contains([]string{"building", "ready", "failed"}, s.Status) {
		return apis.NewBadRequestError("Invalid status.", nil)
	}
	previous := v.GetString("status")
	v.Set("built_by", runnerID)
	v.Set("status", s.Status)
	if s.ParentVersion != "" && s.ParentVersion != v.GetString("parent_version") {
		parent, err := app.FindRecordById("runtime_versions", s.ParentVersion)
		if err != nil || parent.GetString("pool") != v.GetString("pool") {
			return apis.NewBadRequestError("Unknown parent version.", nil)
		}
		v.Set("parent_version", s.ParentVersion)
	}
	if s.Status == "ready" {
		v.Set("freebsd_version", s.FreeBSDVersion)
		v.Set("osversion", s.OSVersion)
		v.Set("packages", s.Packages)
		v.Set("size_bytes", s.SizeBytes)
		v.Set("total_bytes", s.TotalBytes)
		v.Set("audit", s.Audit)
		v.Set("built_at", types.NowDateTime())
	}
	if err := app.Save(v); err != nil {
		return err
	}
	// A new ready version can retire unused templates, then Stay Current moves
	// services that are still pinned to an older version of this runtime.
	if s.Status == "ready" && previous != "ready" {
		retireUnusedRuntimeVersions(app)
		if err := reconcileRuntimeUpdates(app); err != nil {
			app.Logger().Error("updating service runtimes", "runtime_version", v.Id, "error", err)
		}
	}
	return nil
}
