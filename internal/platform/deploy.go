package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A runner counts as available if it heartbeated this recently.
const runnerFreshness = 60 * time.Second

type deployRequest struct {
	Ref string `json:"ref"`
}

// deploy starts a deploy of a service from the console.
func (p *Platform) deploy(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	var req deployRequest
	_ = e.BindBody(&req)
	if err := prepareGitHubCloneToken(e.Request.Context(), e.App, svc); err != nil {
		return githubCredentialError(err)
	}
	deployment, err := startDeploy(e.App, svc, deployOptions{Ref: req.Ref, CreatedBy: principalUserID(e.Auth)})
	var unmet *unmetEnvError
	switch {
	case errors.As(err, &unmet):
		return e.BadRequestError(unmet.msg, nil)
	case errors.Is(err, errNoRuntime):
		return e.BadRequestError("The service's runtime isn't built for this pool yet.", nil)
	case errors.Is(err, errNoRunnerInPool):
		return e.BadRequestError("No runner is available in the tier's pool.", nil)
	case err != nil:
		return err
	}
	return e.JSON(200, deployment)
}

// deployOptions say what a deploy checks out and who started it. Ref defaults to the service's
// branch. A pinned deploy's Ref is a full commit SHA, checked out exactly or not at all.
type deployOptions struct {
	Ref       string
	Pinned    bool
	CreatedBy string
	Webhook   string
	// The deployment's first event, in place of "Checking out <ref>".
	Message string
}

// unmetEnvError is a deploy refused because a required variable is unset.
type unmetEnvError struct{ msg string }

func (e *unmetEnvError) Error() string { return e.msg }

var (
	errNoRuntime      = errors.New("the runtime isn't built for the pool")
	errNoRunnerInPool = errors.New("no runner is available in the pool")
)

// startDeploy starts a deploy of a service: a release for its runner to check out, and a
// deployment record that follows it until the service's jail runs the new commit.
func startDeploy(app core.App, svc *core.Record, opts deployOptions) (*core.Record, error) {
	if msg := unmetRequiredEnv(app, svc); msg != "" {
		return nil, &unmetEnvError{msg}
	}
	ref := opts.Ref
	if ref == "" {
		ref = serviceRef(svc)
	}

	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		return nil, err
	}
	pool := tierPool(app, tier)
	rv, err := latestReadyRuntimeVersion(app, svc.GetString("runtime"), pool)
	if err != nil {
		return nil, errNoRuntime
	}
	runner, err := runnerFor(app, svc, pool)
	if err != nil {
		return nil, errNoRunnerInPool
	}

	// An application has nothing to check out: its release is ready at once.
	appName := ""
	if rt, err := app.FindRecordById("runtimes", svc.GetString("runtime")); err == nil && rt.GetBool("application") {
		if appName = rt.GetString("display_name"); appName == "" {
			appName = rt.GetString("name")
		}
	}
	pinned := opts.Pinned
	status, depStatus, message := "queued", "checking_out", "Checking out "+ref
	if filename := svc.GetString("source_filename"); filename != "" {
		ref, pinned = filename, false
		message = "Preparing " + filename
	}
	if appName != "" {
		status, depStatus, message, ref, pinned = "ready", "rolling_out", "Starting "+appName, "", false
	}
	if opts.Message != "" && depStatus == "checking_out" {
		message = opts.Message
	}

	var deployment, release *core.Record
	var reused bool
	err = app.RunInTransaction(func(tx core.App) error {
		releases, err := tx.FindAllRecords("releases", dbx.HashExp{"service": svc.Id})
		if err != nil {
			return err
		}
		version := 0
		for _, r := range releases {
			version = max(version, r.GetInt("version"))
		}
		dataset := "keep"
		if appName != "" {
			dataset = "none" // an application has no checkout
		}
		source, err := sealedValue(tx, svc, "source_code")
		if err != nil {
			return err
		}
		root := storedRoot(svc.GetString("root_dir"))
		// An editor file's hash is known here. The same file and the same build
		// inputs keep the running tree, so nothing is checked out.
		var priorTree, priorCommit string
		if appName == "" && svc.GetString("source_filename") != "" {
			if cur, findErr := tx.FindRecordById("releases", svc.GetString("release")); findErr == nil {
				sum := editorCommit(svc.GetString("source_filename"), source)
				if cur.GetString("commit_sha") == sum && samePortNumbers(cur, svc) &&
					sameBuildInputs(cur, svc.GetString("build_script"), root, rv.Id, svc.GetBool("compiled"), svc.GetString("target_binary")) &&
					treeKept(tx, cur) {
					if priorTree = releaseTree(cur); priorTree != "" {
						reused = true
						priorCommit = sum
						status, depStatus, message = "ready", "rolling_out", reuseBuildMessage
						dataset = "none"
					}
				}
			}
		}
		fields := map[string]any{
			"service":                svc.Id,
			"namespace":              svc.GetString("namespace"),
			"version":                version + 1,
			"ref":                    ref,
			"pinned":                 pinned,
			"runtime_version":        rv.Id,
			"runtime":                rv.GetString("runtime"),
			"pool":                   rv.GetString("pool"),
			"runtime_version_number": rv.GetInt("version"),
			"runtime_version_string": rv.GetString("runtime_version"),
			"entrypoint":             releaseEntrypoint(tx, svc, svc.GetString("entrypoint")),
			"build_script":           svc.GetString("build_script"),
			"compiled":               svc.GetBool("compiled"),
			"target_binary":          svc.GetString("target_binary"),
			"source_filename":        svc.GetString("source_filename"),
			"source_code":            source,
			"root_dir":               root,
			"port":                   svc.GetInt("port"),
			"additional_ports":       additionalPorts(svc),
			"status":                 status,
			"runner":                 runner.Id,
			"env_version":            svc.GetInt("env_version"),
			"reason":                 "deploy",
			"dataset":                dataset,
		}
		if reused {
			fields["commit_sha"] = priorCommit
			fields["tree"] = priorTree
			fields["checked_out_at"] = types.NowDateTime()
		}
		rel, err := newRecord(tx, "releases", fields)
		if err != nil {
			return err
		}
		if dataset == "keep" {
			rel.Set("tree", rel.Id)
			if err := tx.Save(rel); err != nil {
				return err
			}
		}
		release = rel
		fromRelease := svc.GetString("release")
		if reused {
			if err := setRelease(tx, svc.Id, rel); err != nil {
				return err
			}
		}
		deployment, err = newRecord(tx, "deployments", map[string]any{
			"service":      svc.Id,
			"namespace":    svc.GetString("namespace"),
			"release":      rel.Id,
			"from_release": fromRelease,
			"kind":         "deploy",
			"status":       depStatus,
			"events":       []deployEvent{{At: types.NowDateTime().String(), Message: message}},
			"created_by":   opts.CreatedBy,
			"webhook":      opts.Webhook,
		})
		return err
	})
	if err != nil {
		return nil, err
	}
	if err := pruneReleases(app, svc.Id); err != nil {
		app.Logger().Error("pruning releases", "service", svc.Id, "error", err)
	}
	if appName != "" {
		if err := setRelease(app, svc.Id, release); err != nil {
			return nil, err
		}
	}
	if appName != "" || reused {
		if err := updateDeployments(app, svc.Id); err != nil {
			app.Logger().Error("updating deployments", "error", err)
		}
	}
	return deployment, nil
}

type deployEvent struct {
	At      string `json:"at"`
	Message string `json:"message"`
}

// releaseTree is the release whose checkout dataset cells of rel mount.
// A release with no dataset of its own (an environment release, an application) keeps
// that on tree. An older release, from before per-release checkouts, is its own id.
func releaseTree(rel *core.Record) string {
	if rel == nil {
		return ""
	}
	if t := rel.GetString("tree"); t != "" {
		return t
	}
	if rel.GetString("dataset") == "none" {
		return ""
	}
	return rel.Id
}

// reuseBuildMessage is the deployment event when a deploy keeps the running tree.
const reuseBuildMessage = "No code change, so the existing build is used."

// storedRoot is the working directory written on a release. An empty service
// root and "/" are both the service root, so later deploys can tell them from
// a release that never stored a directory.
func storedRoot(raw string) string {
	raw = strings.Trim(strings.TrimSpace(raw), "/")
	if raw == "" || raw == "." {
		return "/"
	}
	return raw
}

// knownRoot reports a directory a release actually stored. Empty is unknown.
func knownRoot(stored string) (string, bool) {
	if strings.TrimSpace(stored) == "" {
		return "", false
	}
	return storedRoot(stored), true
}

// editorCommit matches the runner's hash of an editor file: SHA-256 of the
// filename, a NUL, and the file contents.
func editorCommit(filename, code string) string {
	sum := sha256.Sum256([]byte(filename + "\x00" + code))
	return hex.EncodeToString(sum[:])
}

// sameBuildInputs reports whether current is a ready release of the same
// script, directory, runtime version, and compiled file. root is a storedRoot value.
func sameBuildInputs(current *core.Record, script, root, runtime string, compiled bool, target string) bool {
	if current == nil || current.GetString("status") != "ready" {
		return false
	}
	cur, ok := knownRoot(current.GetString("root_dir"))
	if !ok || cur != root {
		return false
	}
	return current.GetString("build_script") == script &&
		current.GetString("runtime_version") == runtime &&
		current.GetBool("compiled") == compiled &&
		current.GetString("target_binary") == target
}

// sameBuild compares two releases. An empty root_dir on either side is unknown.
func sameBuild(current, next *core.Record) bool {
	root, ok := knownRoot(next.GetString("root_dir"))
	if !ok {
		return false
	}
	return samePortNumbers(current, next) && sameBuildInputs(current, next.GetString("build_script"), root, next.GetString("runtime_version"), next.GetBool("compiled"), next.GetString("target_binary"))
}

// treeKept reports whether the checkout rel's cells mount is still held.
// A dataset from before the field existed counts as held. drop, gone, and none do not.
func treeKept(app core.App, rel *core.Record) bool {
	id := releaseTree(rel)
	if id == "" {
		return false
	}
	owner := rel
	if id != rel.Id {
		var err error
		owner, err = app.FindRecordById("releases", id)
		if err != nil {
			return false
		}
	}
	switch owner.GetString("dataset") {
	case "", "keep":
		return true
	default:
		return false
	}
}

// reuseReadyRelease points rel at the service's running tree when the reported
// commit and the build inputs match that release. It reports whether it did.
func reuseReadyRelease(app core.App, rel *core.Record) bool {
	svc, err := app.FindRecordById("services", rel.GetString("service"))
	if err != nil || svc.GetString("release") == "" || svc.GetString("release") == rel.Id {
		return false
	}
	cur, err := app.FindRecordById("releases", svc.GetString("release"))
	if err != nil {
		return false
	}
	sha := rel.GetString("commit_sha")
	if sha == "" || sha != cur.GetString("commit_sha") || !sameBuild(cur, rel) || !treeKept(app, cur) {
		return false
	}
	tree := releaseTree(cur)
	if tree == "" || tree == rel.Id {
		return false
	}
	rel.Set("tree", tree)
	rel.Set("dataset", "none")
	return true
}

// retireRunnerCheckouts marks this runner's finished checkouts that nothing mounts.
func retireRunnerCheckouts(app core.App, runnerID string) error {
	rels, err := app.FindRecordsByFilter("releases", "runner = {:r} && dataset = 'keep' && status = 'ready'", "", 0, 0, dbx.Params{"r": runnerID})
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, rel := range rels {
		id := rel.GetString("service")
		if seen[id] {
			continue
		}
		seen[id] = true
		if err := retireReleaseDatasets(app, id); err != nil {
			return err
		}
	}
	return nil
}

// retireReleaseDatasets marks checkouts nothing mounts any more for destruction.
// The current tree, a cell's tree, and a checkout still being prepared stay.
func retireReleaseDatasets(app core.App, serviceID string) error {
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	if id := svc.GetString("release"); id != "" {
		if rel, err := app.FindRecordById("releases", id); err == nil {
			if t := releaseTree(rel); t != "" {
				keep[t] = true
			}
		}
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": serviceID})
	if err != nil {
		return err
	}
	for _, c := range cells {
		rel, err := app.FindRecordById("releases", c.GetString("release"))
		if err != nil {
			continue
		}
		if t := releaseTree(rel); t != "" {
			keep[t] = true
		}
	}
	rels, err := app.FindAllRecords("releases", dbx.HashExp{"service": serviceID})
	if err != nil {
		return err
	}
	for _, r := range rels {
		if r.GetString("dataset") != "keep" {
			continue
		}
		switch r.GetString("status") {
		case "queued", "checking_out", "building":
			continue
		}
		if keep[r.Id] {
			continue
		}
		r.Set("dataset", "drop")
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}

// keepReleases is how many of a service's newest releases keep their history.
const keepReleases = 50

// pruneReleases drops what old releases no longer need. A release whose tree nothing runs loses
// its copy of the editor source, and one past keepReleases goes, with its deployment.
func pruneReleases(app core.App, serviceID string) error {
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	if id := svc.GetString("release"); id != "" {
		keep[id] = true
		if rel, err := app.FindRecordById("releases", id); err == nil {
			keep[releaseTree(rel)] = true
		}
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": serviceID})
	if err != nil {
		return err
	}
	for _, c := range cells {
		keep[c.GetString("release")] = true
		if rel, err := app.FindRecordById("releases", c.GetString("release")); err == nil {
			keep[releaseTree(rel)] = true
		}
	}
	releases, err := app.FindRecordsByFilter("releases", "service = {:s}", "-version", 0, 0, dbx.Params{"s": serviceID})
	if err != nil {
		return err
	}
	for i, rel := range releases {
		if keep[rel.Id] {
			continue
		}
		switch rel.GetString("status") {
		case "queued", "checking_out", "building":
			continue
		}
		if i >= keepReleases && rel.GetString("dataset") != "keep" && rel.GetString("dataset") != "drop" {
			deployments, err := app.FindAllRecords("deployments", dbx.HashExp{"release": rel.Id})
			if err != nil {
				return err
			}
			for _, dep := range deployments {
				if err := app.Delete(dep); err != nil {
					return err
				}
			}
			if err := app.Delete(rel); err != nil {
				return err
			}
			continue
		}
		if rel.GetString("source_code_sealed") != "" {
			rel.Set("source_code", "")
			if err := app.Save(rel); err != nil {
				return err
			}
		}
	}
	return nil
}

func newRecord(app core.App, collection string, fields map[string]any) (*core.Record, error) {
	col, err := app.FindCollectionByNameOrId(collection)
	if err != nil {
		return nil, err
	}
	r := core.NewRecord(col)
	for k, v := range fields {
		r.Set(k, v)
	}
	return r, app.Save(r)
}

func latestReadyRuntimeVersion(app core.App, runtimeID, poolID string) (*core.Record, error) {
	recs, err := app.FindRecordsByFilter("runtime_versions",
		"runtime = {:rt} && pool = {:pool} && status = 'ready'", "-version", 1, 0, dbx.Params{"rt": runtimeID, "pool": poolID})
	if err != nil {
		return nil, err
	}
	if len(recs) == 0 {
		return nil, errNoRelease
	}
	return recs[0], nil
}

// runnerFor keeps a service on the runner its cells already run on (its checkout lives
// there), or picks the fresh, ready runner in the pool running the fewest cells.
// v0 places all of a service's cells on one runner.
func runnerFor(app core.App, svc *core.Record, poolID string) (*core.Record, error) {
	// A service with volumes runs where they live.
	if r, err := volumeRunner(app, svc.Id); err != nil {
		return nil, err
	} else if r != nil {
		if !fresh(r) {
			return nil, errNoRunner
		}
		return r, nil
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	for _, c := range cells {
		if r, err := app.FindRecordById("runners", c.GetString("runner")); err == nil && r.GetString("pool") == poolID && fresh(r) {
			return r, nil
		}
	}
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
		n, _ := app.CountRecords("cells", dbx.HashExp{"runner": r.Id})
		if best == nil || n < bestCount {
			best, bestCount = r, n
		}
	}
	if best == nil {
		return nil, errNoRunner
	}
	return best, nil
}

func fresh(runner *core.Record) bool {
	return time.Since(runner.GetDateTime("last_heartbeat").Time()) <= runnerFreshness
}

// setRelease makes a ready release the one a service's cells should run, and rolls them.
func setRelease(app core.App, serviceID string, rel *core.Record) error {
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return err
	}
	if svc.GetString("release") != rel.Id {
		svc.Set("release", rel.Id)
		// A deployment starts a sleeping on-demand service, so the new release is ready
		// to serve instead of cold-starting on the next request. An awake service rolls as
		// usual: marking it waking would let a failed replacement retire the healthy cell.
		if configuredOnDemand(svc) && svc.GetDateTime("waking_since").IsZero() {
			running, err := app.CountRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
			if err != nil {
				return err
			}
			if running == 0 {
				svc.Set("waking_since", types.NowDateTime())
			}
		}
		if err := app.Save(svc); err != nil {
			return err
		}
	}
	return reconcileCells(app, svc.Id)
}

// reconcileCells rolls a service's cells toward its release, tier and cell count, without
// downtime: each slot gets a new cell first, and the old cell in that slot is stopped only
// once the new one is running and healthy. Stopped cells are removed when their runner
// reports them gone (see cellStatus).
func reconcileCells(app core.App, serviceID string) error {
	return app.RunInTransaction(func(tx core.App) error {
		svc, err := tx.FindRecordById("services", serviceID)
		if err != nil {
			return nil // deleted; its cells went with it
		}
		rel, err := tx.FindRecordById("releases", svc.GetString("release"))
		if err != nil {
			return nil // nothing deployed yet
		}
		tier, err := tx.FindRecordById("tiers", svc.GetString("tier"))
		if err != nil {
			return err
		}
		placed := tierResources(tier)
		cells, err := tx.FindAllRecords("cells", dbx.HashExp{"service": serviceID})
		if err != nil {
			return err
		}
		var network *core.Record
		if id := svc.GetString("network"); id != "" {
			if network, err = tx.FindRecordById("networks", id); err != nil {
				return err
			}
		}
		// Volumes can't be mounted by two cells at once: with any, a slot's old cell stops
		// before its replacement starts (a short gap instead of the usual overlap).
		mounts, err := serviceMounts(tx, serviceID)
		if err != nil {
			return err
		}
		exclusive := len(mounts) > 0
		current := func(c *core.Record) bool {
			return c.GetString("release") == rel.Id && c.GetString("tier") == tier.Id && c.GetString("network") == svc.GetString("network") &&
				sameMounts(cellMounts(c), mounts)
		}
		healthy := func(c *core.Record) bool {
			return c.GetString("actual_state") == "running" && !c.GetDateTime("ready_at").IsZero()
		}

		count := svc.GetInt("cell_count")
		if svc.GetBool("ondemand") && svc.GetDateTime("waking_since").IsZero() {
			count = 0
			for _, c := range cells {
				if c.GetString("desired_state") == "running" {
					count = 1
					break
				}
			}
		}
		// A stopped service takes nothing from its namespace's limits, so it runs nothing.
		if svc.GetString("desired_state") != "running" {
			count = 0
		}
		// A paid tier stops while the namespace is below zero. The cell count stays, so a
		// later balance brings the same cells back. A free tier and a system namespace keep running.
		if tier.GetFloat("credits_per_hour") > 0 {
			if ns, err := tx.FindRecordById("namespaces", svc.GetString("namespace")); err == nil && namespaceOverdrawn(ns) {
				count = 0
				if !svc.GetDateTime("waking_since").IsZero() {
					if err := setWakeTime(tx, svc.Id, ""); err != nil {
						return err
					}
				}
			}
		}
		// A volume being filled with another volume's files isn't ready to mount: the service
		// starts once the copy is done (see applyVolumeStatus).
		if copying, err := tx.CountRecords("volumes", dbx.NewExp(
			"service = {:s} AND desired_state = 'present' AND copy_from != '' AND status != 'ready'", dbx.Params{"s": serviceID})); err != nil {
			return err
		} else if copying > 0 {
			count = 0
		}
		for slot := 0; slot < count; slot++ {
			found, blocked := false, false
			for _, c := range cells {
				if c.GetInt("slot") != slot {
					continue
				}
				if current(c) && c.GetString("desired_state") == "running" {
					found = true
				} else if exclusive {
					blocked = true // an old cell still holds the volumes, running or stopping
				}
			}
			if found || blocked {
				continue
			}
			if exclusive {
				// A volume that just moved here may still be mounted by another service's old cell.
				if busy, err := volumesInUseElsewhere(tx, serviceID, mounts); err != nil {
					return err
				} else if busy {
					continue
				}
			}
			address := ""
			if network != nil {
				if address, err = allocateAddress(tx, network); err != nil {
					return err
				}
			}
			allocated, err := newRecord(tx, "cells", map[string]any{
				"mounts":           mountsJSON(mounts),
				"network":          svc.GetString("network"),
				"network_address":  address,
				"service":          serviceID,
				"namespace":        svc.GetString("namespace"),
				"release":          rel.Id,
				"runner":           rel.GetString("runner"),
				"slot":             slot,
				"tier":             tier.Id,
				"placed_resources": string(placed),
				"desired_state":    "running",
				"actual_state":     "pending",
			})
			if err != nil {
				return err
			}
			if svc.GetBool("ondemand") {
				_, err = tx.DB().Insert("ondemand_cell_minimums", dbx.Params{"cell": allocated.Id, "namespace": svc.GetString("namespace"), "service": svc.Id, "tier": tier.Id, "name": svc.GetString("name"), "tier_name": tier.GetString("name"), "until_ms": time.Now().Add(onDemandMinBillWindow).UnixMilli()}).Execute()
				if err != nil {
					return err
				}
			}
		}

		// Retire cells that are outdated (once their slot's replacement is healthy) or
		// beyond the cell count.
		for _, c := range cells {
			if c.GetString("desired_state") != "running" {
				continue
			}
			slot := c.GetInt("slot")
			retire := slot >= count || (exclusive && !current(c))
			if !retire && !current(c) {
				for _, n := range cells {
					if n.GetInt("slot") == slot && current(n) && healthy(n) {
						retire = true
					}
				}
			}
			if retire {
				// Keep an exclusive-volume rollout awake across the gap between jails.
				if exclusive && count > 0 && svc.GetBool("ondemand") && svc.GetDateTime("waking_since").IsZero() {
					if err := setWakeTime(tx, svc.Id, types.NowDateTime().String()); err != nil {
						return err
					}
				}
				c.Set("desired_state", "stopped")
				if err := tx.Save(c); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// updateDeployments moves a service's open deployment forward from what its runners report.
func updateDeployments(app core.App, serviceID string) error {
	deps, err := app.FindRecordsByFilter("deployments",
		"service = {:svc} && (status = 'checking_out' || status = 'building' || status = 'rolling_out')", "-created", 0, 0, dbx.Params{"svc": serviceID})
	if err != nil {
		return err
	}
	svc, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return nil
	}
	current, _ := app.FindRecordById("releases", svc.GetString("release"))
	for _, dep := range deps {
		rel, err := app.FindRecordById("releases", dep.GetString("release"))
		if err != nil {
			continue
		}
		// A newer activated release supersedes every deployment kind, including
		// manual deploys and environment changes still checking out or rolling out.
		if current != nil && current.Id != rel.Id && current.GetInt("version") > rel.GetInt("version") {
			dep.Set("superseded", true)
			finishDeployment(app, dep, "failed", "Deployment superseded by a newer active release")
			continue
		}
		switch {
		case rel.GetString("status") == "failed":
			finishDeployment(app, dep, "failed", "Couldn't deploy "+rel.GetString("ref")+": "+rel.GetString("error"))
		case rel.GetString("status") == "building" && dep.GetString("status") == "checking_out":
			dep.Set("status", "building")
			_ = app.Save(dep)
		case rel.GetString("status") == "ready" && (dep.GetString("status") == "checking_out" || dep.GetString("status") == "building"):
			dep.Set("status", "rolling_out")
			if rel.GetString("dataset") == "none" {
				addEvent(dep, reuseBuildMessage)
			} else {
				addEvent(dep, "Checked out "+short(rel.GetString("commit_sha"))+"; starting new cells")
			}
			_ = app.Save(dep)
			fallthrough
		case dep.GetString("status") == "rolling_out":
			if svc.GetString("release") != rel.Id {
				if dep.GetString("kind") == "upgrade" {
					dep.Set("superseded", true)
					finishDeployment(app, dep, "failed", "Automatic runtime upgrade superseded by another deployment")
				}
				continue // a newer deploy took over
			}
			if status, msg := rollout(app, svc, rel); status != "" {
				finishDeployment(app, dep, status, msg)
			}
		}
	}
	return nil
}

// rollout reports whether every slot runs a healthy cell of the release ("succeeded"),
// or a cell of it failed ("failed"); "" while it's still going.
func rollout(app core.App, svc, rel *core.Record) (string, string) {
	if svc.GetString("desired_state") != "running" {
		return "succeeded", "The service is stopped, so no cells were started"
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": rel.Id, "desired_state": "running"})
	if err != nil {
		return "", ""
	}
	if svc.GetBool("ondemand") && svc.GetDateTime("waking_since").IsZero() && len(cells) == 0 {
		// A deployment wakes a sleeping service. If that wake failed, its cell was
		// retired, so report the failure instead of a sleeping success.
		failed, err := app.FindRecordsByFilter("cells", "service = {:svc} && release = {:rel} && actual_state = 'failed'", "", 1, 0,
			dbx.Params{"svc": svc.Id, "rel": rel.Id})
		if err != nil {
			return "", ""
		}
		if len(failed) > 0 {
			return "failed", fmt.Sprintf("Cell %d failed to start: %s", failed[0].GetInt("slot"), failed[0].GetString("last_exit_reason"))
		}
		n, err := app.CountRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		if err == nil && n == 0 {
			return "succeeded", "The service is sleeping, so no cells were started"
		}
	}
	ready := 0
	for _, c := range cells {
		switch {
		case c.GetString("actual_state") == "failed":
			return "failed", fmt.Sprintf("Cell %d failed to start: %s", c.GetInt("slot"), c.GetString("last_exit_reason"))
		case c.GetString("actual_state") == "running" && !c.GetDateTime("ready_at").IsZero():
			ready++
		}
	}
	if count := svc.GetInt("cell_count"); ready >= count {
		if sha := rel.GetString("commit_sha"); sha != "" {
			return "succeeded", fmt.Sprintf("%d of %d cells running %s", ready, count, short(sha))
		}
		return "succeeded", fmt.Sprintf("%d of %d cells running", ready, count)
	}
	return "", ""
}

func finishDeployment(app core.App, dep *core.Record, status, message string) {
	dep.Set("status", status)
	addEvent(dep, message)
	_ = app.Save(dep)
}

func addEvent(dep *core.Record, message string) {
	var events []deployEvent
	_ = json.Unmarshal([]byte(dep.GetString("events")), &events)
	events = append(events, deployEvent{At: types.NowDateTime().String(), Message: message})
	dep.Set("events", events)
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func (p *Platform) bindDeploys() {
	// Count, tier and network changes apply right away: cells are added, removed or rolled.
	p.app.OnRecordAfterUpdateSuccess("services").BindFunc(func(e *core.RecordEvent) error {
		if err := reconcileCells(e.App, e.Record.Id); err != nil {
			e.App.Logger().Error("reconciling cells", "service", e.Record.Id, "error", err)
		}
		return e.Next()
	})
}

// defaultTmpfsCapMB is the scratch cap when a tier leaves tmpfs_mb empty.
const defaultTmpfsCapMB = 256

// tmpfsMB is the scratch a cell of this tier gets, in MB. A set tmpfs_mb replaces
// the default, which is a quarter of memory_mb, capped at defaultTmpfsCapMB, and
// at least 1 MB when the tier has memory. Scratch is not part of memory_mb.
func tmpfsMB(tier *core.Record) int {
	if n := tier.GetInt("tmpfs_mb"); n > 0 {
		return n
	}
	memory := tier.GetInt("memory_mb")
	n := memory / 4
	if n > defaultTmpfsCapMB {
		n = defaultTmpfsCapMB
	}
	if n < 1 && memory > 0 {
		n = 1
	}
	return n
}

// tierResources is what a cell or build gets from its tier: rctl rules, the network
// caps the runner applies with dummynet, and the resolved scratch size. Cells keep
// it as placed_resources, so editing a tier never changes running cells. Zero network
// fields mean that direction is unlimited. Builds ignore tmpfs_mb. Their clone is writable.
func tierResources(tier *core.Record) json.RawMessage {
	b, _ := json.Marshal(map[string]any{
		"cpu":             tier.GetFloat("cpu"),
		"memory_mb":       tier.GetInt("memory_mb"),
		"tmpfs_mb":        tmpfsMB(tier),
		"max_processes":   tier.GetInt("max_processes"),
		"max_open_files":  tier.GetInt("max_open_files"),
		"disk_read_mbps":  tier.GetInt("disk_read_mbps"),
		"disk_write_mbps": tier.GetInt("disk_write_mbps"),
		"net_up_mbps":     tier.GetInt("net_up_mbps"),
		"net_down_mbps":   tier.GetInt("net_down_mbps"),
	})
	return b
}
