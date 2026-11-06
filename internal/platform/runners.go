package platform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"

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

// registerRunner turns a pool join token into a runner identity.
func (p *Platform) registerRunner(e *core.RequestEvent) error {
	var req api.RegisterRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	resp, err := enrollRunner(e.Request.Context(), e.App, req)
	if err != nil {
		return err
	}
	return e.JSON(200, resp)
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

func (p *Platform) heartbeat(e *core.RequestEvent) error {
	var hb api.Heartbeat
	if err := e.BindBody(&hb); err != nil {
		return e.BadRequestError("Invalid body.", err)
	}
	rev, err := applyHeartbeat(e.Request.Context(), e.App, e.Auth, hb)
	if err != nil {
		return err
	}
	return e.JSON(200, map[string]int64{"revision": rev})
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

// cellStatus records what a runner reports about one of its cells.
func (p *Platform) cellStatus(e *core.RequestEvent) error {
	cell, err := recordOwnedBy(e.App, e.Auth.Id, "cells", e.Request.PathValue("id"), "runner")
	if err != nil {
		return err
	}
	var s api.CellStatus
	if err := e.BindBody(&s); err != nil {
		return e.BadRequestError("Invalid status.", err)
	}
	if err := applyCellStatus(e.Request.Context(), e.App, cell, s); err != nil {
		return err
	}
	return e.NoContent(204)
}

// applyCellStatus writes a cell report and runs the follow-up reconciliation.
func applyCellStatus(ctx context.Context, app core.App, cell *core.Record, s api.CellStatus) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !slices.Contains(cellStates, s.ActualState) {
		return apis.NewBadRequestError("Invalid status.", nil)
	}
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

func (p *Platform) releaseStatus(e *core.RequestEvent) error {
	rel, err := recordOwnedBy(e.App, e.Auth.Id, "releases", e.Request.PathValue("id"), "runner")
	if err != nil {
		return err
	}
	var s api.ReleaseStatus
	if err := e.BindBody(&s); err != nil {
		return e.BadRequestError("Invalid status.", err)
	}
	if err := applyReleaseStatus(e.Request.Context(), e.App, rel, s); err != nil {
		return err
	}
	return e.NoContent(204)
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
	startedBuilding := s.Status == "building" && rel.GetString("status") != "building"
	rel.Set("status", s.Status)
	rel.Set("error", s.Error)
	if s.CommitSHA != "" {
		rel.Set("commit_sha", s.CommitSHA)
	}
	if s.Status == "ready" {
		rel.Set("checked_out_at", types.NowDateTime())
	}
	if s.DatasetGone {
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
			addEvent(dep, "Checked out "+short(s.CommitSHA)+"; building")
			_ = app.Save(dep)
		}
	}
	if s.Status == "ready" {
		// The service's cells now roll onto this release.
		if err := setRelease(app, rel.GetString("service"), rel); err != nil {
			return err
		}
	}
	if err := updateDeployments(app, rel.GetString("service")); err != nil {
		app.Logger().Error("updating deployments", "error", err)
	}
	return nil
}

// RuntimeVersionStatus is what the building runner reports about a runtime version.
type RuntimeVersionStatus struct {
	Status         string         `json:"status"`
	FreeBSDVersion string         `json:"freebsd_version"`
	OSVersion      int            `json:"osversion"`
	Packages       []string       `json:"packages"`
	SizeBytes      int64          `json:"size_bytes"`
	Audit          map[string]any `json:"audit"`
	// Set once the runner has destroyed a retired version's dataset.
	Destroyed bool `json:"destroyed"`
}

func (p *Platform) runtimeVersionStatus(e *core.RequestEvent) error {
	v, err := loadPoolRuntimeVersion(e.App, e.Auth, e.Request.PathValue("id"))
	if err != nil {
		return err
	}
	var s RuntimeVersionStatus
	if err := e.BindBody(&s); err != nil {
		return e.BadRequestError("Invalid status.", err)
	}
	if err := applyRuntimeVersionStatus(e.Request.Context(), e.App, e.Auth.Id, v, s); err != nil {
		return err
	}
	return e.NoContent(204)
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
	v.Set("built_by", runnerID)
	v.Set("status", s.Status)
	if s.Status == "ready" {
		v.Set("freebsd_version", s.FreeBSDVersion)
		v.Set("osversion", s.OSVersion)
		v.Set("packages", s.Packages)
		v.Set("size_bytes", s.SizeBytes)
		v.Set("audit", s.Audit)
		v.Set("built_at", types.NowDateTime())
	}
	if err := app.Save(v); err != nil {
		return err
	}
	// A new ready version means older templates may no longer be needed.
	if s.Status == "ready" {
		retireUnusedRuntimeVersions(app)
	}
	return nil
}
