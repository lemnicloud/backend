package platform

import (
	"context"
	"encoding/json"
	"fmt"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

const stayCurrentRequiredKey = "services.stay_current_required"

// Save the policy and enable the single service flag atomically. Do not validate
// or rewrite unrelated service settings as part of enforcing the policy.
func saveStayCurrentPolicy(e *core.RecordEvent) error {
	if e.Record.GetString("key") != stayCurrentRequiredKey || e.Record.GetString("value") != "true" {
		return e.Next()
	}
	app := e.App
	defer func() { e.App = app }()
	return app.RunInTransaction(func(tx core.App) error {
		e.App = tx
		if err := e.Next(); err != nil {
			return err
		}
		_, err := tx.DB().NewQuery("UPDATE services SET stay_current = TRUE WHERE stay_current = FALSE").Execute()
		return err
	})
}

func stayCurrentRequired(app core.App) bool {
	var required bool
	_ = json.Unmarshal([]byte(configRaw(app, stayCurrentRequiredKey)), &required)
	return required
}

func (p *Platform) bindRuntimeUpdates() {
	p.app.OnRecordCreateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		info, err := e.RequestInfo()
		if err != nil {
			return err
		}
		if _, supplied := info.Body["stay_current"]; !supplied {
			e.Record.Set("stay_current", true)
		}
		return e.Next()
	})
	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		if !e.Record.GetBool("stay_current") && stayCurrentRequired(e.App) {
			return validation.Errors{"stay_current": validation.NewError("validation_required", "Stay Current is required by your platform administrator.")}
		}
		return e.Next()
	})
	// Durable reconciliation catches updates missed during a backend restart and waits
	// for ongoing deploys. Limit concurrent automatic deployments across the platform.
	p.app.Cron().MustAdd("runtimeUpdates", "* * * * *", func() {
		if err := reconcileRuntimeUpdates(p.app); err != nil {
			p.app.Logger().Error("updating service runtimes", "error", err)
		}
	})
}

func reconcileRuntimeUpdates(app core.App) error {
	// Recover missed runner reports before active deployments block either an
	// individual service or the global automatic-upgrade concurrency limit.
	open, err := app.FindRecordsByFilter("deployments", "status = 'checking_out' || status = 'building' || status = 'rolling_out'", "", 0, 0)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, dep := range open {
		id := dep.GetString("service")
		if !seen[id] {
			seen[id] = true
			if err := updateDeployments(app, id); err != nil {
				return err
			}
		}
	}
	services, err := app.FindRecordsByFilter("services", "stay_current = true && desired_state = 'running' && cell_count > 0 && release != ''", "updated,id", 0, 0)
	if err != nil {
		return err
	}
	for _, candidate := range services {
		if err := prepareGitHubCloneToken(context.Background(), app, candidate); err != nil {
			app.Logger().Warn("preparing GitHub credentials for a runtime upgrade", "service", candidate.Id, "error", err)
			continue
		}
		full := false
		err := app.RunInTransaction(func(tx core.App) error {
			active, err := tx.CountRecords("deployments", dbx.HashExp{"kind": "upgrade", "status": []any{"checking_out", "building", "rolling_out"}})
			if err != nil {
				return err
			}
			if active >= 4 {
				full = true
				return nil
			}
			svc, err := tx.FindRecordById("services", candidate.Id)
			if err != nil {
				return nil
			}
			if !svc.GetBool("stay_current") || svc.GetString("desired_state") != "running" || svc.GetInt("cell_count") == 0 {
				return nil
			}
			_, err = upgradeServiceRuntime(tx, svc)
			return err
		})
		if err != nil {
			app.Logger().Error("upgrading service runtime", "service", candidate.Id, "error", err)
			if activityErr := runtimeUpgradeFailure(app, candidate); activityErr != nil {
				app.Logger().Error("recording runtime upgrade failure", "service", candidate.Id, "error", activityErr)
			}
		}
		if full {
			break
		}
	}
	return nil
}

// deployedRuntime is the runtime, pool, and version number a release was built with.
// The release's copy is used when it is set. The version row is used only when that
// copy is empty. When both are empty, the service's runtime and version 0 are returned.
func deployedRuntime(app core.App, current, svc *core.Record) (runtimeID, poolID string, version int) {
	if runtimeID = current.GetString("runtime"); runtimeID != "" {
		return runtimeID, current.GetString("pool"), current.GetInt("runtime_version_number")
	}
	if id := current.GetString("runtime_version"); id != "" {
		if old, err := app.FindRecordById("runtime_versions", id); err == nil {
			return old.GetString("runtime"), old.GetString("pool"), old.GetInt("version")
		}
	}
	return svc.GetString("runtime"), "", 0
}

func upgradeServiceRuntime(app core.App, svc *core.Record) (bool, error) {
	open, err := app.CountRecords("deployments", dbx.HashExp{"service": svc.Id, "status": []any{"checking_out", "building", "rolling_out"}})
	if err != nil || open > 0 {
		return false, err
	}
	current, err := app.FindRecordById("releases", svc.GetString("release"))
	if err != nil {
		return false, nil
	}
	// A saved runtime or pool change awaits an explicit deploy, rather than moving
	// the currently deployed code to a different runtime automatically.
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		return false, err
	}
	pool := tierPool(app, tier)
	runtimeID, pinPool, oldVersion := deployedRuntime(app, current, svc)
	if runtimeID != svc.GetString("runtime") || (pinPool != "" && pinPool != pool) {
		return false, nil
	}
	rv, err := latestReadyRuntimeVersion(app, svc.GetString("runtime"), pool)
	if err != nil {
		return false, nil
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		return false, err
	}
	if !rt.GetBool("enabled") {
		return false, nil
	}
	application := rt.GetBool("application")
	// An application's command comes from its runtime. A runtime whose entrypoint changed
	// gets a new release even when the version number did not, so running cells pick it up.
	commandChanged := application && current.GetString("entrypoint") != rt.GetString("entrypoint")
	if rv.GetInt("version") <= oldVersion && !commandChanged {
		return false, nil
	}
	attempt := current.Id + ":" + rv.Id
	if commandChanged {
		attempt += ":" + rt.GetString("entrypoint")
	}
	if svc.GetString("runtime_update_attempt") == attempt {
		return false, nil
	}
	if current.GetString("status") != "ready" || unmetRequiredEnv(app, svc) != "" {
		return false, nil
	}
	runner, err := runnerFor(app, svc, pool)
	if err != nil {
		return false, nil
	} // Retry when the runner is available again.
	if !application && current.GetString("commit_sha") == "" {
		return false, nil
	}
	version := 0
	releases, err := app.FindAllRecords("releases", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return false, err
	}
	for _, r := range releases {
		version = max(version, r.GetInt("version"))
	}
	fields := map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": version + 1,
		"runtime_version": rv.Id, "runner": runner.Id, "env_version": current.GetInt("env_version"),
		"runtime": rv.GetString("runtime"), "pool": rv.GetString("pool"), "runtime_version_number": rv.GetInt("version"),
		"runtime_version_string": rv.GetString("runtime_version"),
		"reason":                 "deploy", "status": "queued", "dataset": "keep",
		"ref": current.GetString("commit_sha"), "pinned": true,
	}
	for _, f := range []string{"entrypoint", "port", "additional_ports", "build_script", "compiled", "target_binary", "root_dir", "source_filename"} {
		fields[f] = current.Get(f)
	}
	if current.GetString("source_filename") != "" {
		// Environment-only releases use another release's tree and have no source copy.
		sourceRelease := current
		if tree := releaseTree(current); tree != "" && tree != current.Id {
			sourceRelease, err = app.FindRecordById("releases", tree)
			if err != nil {
				return false, err
			}
		}
		source, err := sealedValue(app, sourceRelease, "source_code")
		if err != nil {
			return false, err
		}
		fields["source_code"] = source
		fields["ref"], fields["pinned"] = current.GetString("source_filename"), false
	}
	if application {
		// An application's command comes from its runtime, not from the release it is
		// replacing, so a runtime rename reaches the new release.
		fields["entrypoint"] = rt.GetString("entrypoint")
		fields["status"], fields["dataset"], fields["ref"], fields["pinned"] = "ready", "none", "", false
	}
	rel, err := newRecord(app, "releases", fields)
	if err != nil {
		return false, err
	}
	if !application {
		rel.Set("tree", rel.Id)
		if err := app.Save(rel); err != nil {
			return false, err
		}
	}
	status := "checking_out"
	if application {
		status = "rolling_out"
	}
	message := fmt.Sprintf("Stay Current: upgrading runtime v%d → v%d", oldVersion, rv.GetInt("version"))
	if rv.GetInt("version") == oldVersion {
		message = "Stay Current: refreshing the application command"
	}
	deployment, err := newRecord(app, "deployments", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "release": rel.Id,
		"from_release": current.Id, "kind": "upgrade", "status": status,
		"events": []deployEvent{{At: types.NowDateTime().String(), Message: message}},
	})
	if err != nil {
		return false, err
	}
	if err := writeActivity(app, activityEvent{Namespace: svc.GetString("namespace"), Source: "runtime_upgrade", OperationKey: svc.Id + ":" + attempt, Action: "service.runtime_upgrade_requested", ActorKind: "system", ActorID: "runtime_upgrader", ActorLabel: "Automatic runtime upgrade", ResourceType: "service", ResourceID: svc.Id, ResourceName: activityLabel(svc), Result: "accepted", Details: map[string]any{"deployment_id": deployment.Id, "from_release": current.Id, "old_version": oldVersion, "new_version": rv.GetInt("version")}}); err != nil {
		return false, err
	}
	// Persist the attempt independently of retained deployment history. A failed build
	// is attempted once per deployed release/target version, not every scheduler tick.
	svc.Set("runtime_update_attempt", attempt)
	if err := app.Save(svc); err != nil {
		return false, err
	}
	if application {
		if err := setRelease(app, svc.Id, rel); err != nil {
			return false, err
		}
	}
	return true, nil
}

// A manual deployment or an opt-out arriving during an automatic build wins.
// Check and activate in one transaction so an older build cannot take over later.
func activateRuntimeUpgrade(app core.App, rel *core.Record) (bool, error) {
	deps, err := app.FindAllRecords("deployments", dbx.HashExp{"release": rel.Id, "kind": "upgrade"})
	if err != nil || len(deps) == 0 {
		return false, err
	}
	err = app.RunInTransaction(func(tx core.App) error {
		svc, err := tx.FindRecordById("services", rel.GetString("service"))
		if err != nil {
			return err
		}
		newer, err := tx.CountRecords("releases", dbx.NewExp("service = {:s} AND version > {:v}", dbx.Params{"s": svc.Id, "v": rel.GetInt("version")}))
		if err != nil {
			return err
		}
		if deps[0].GetString("status") == "failed" || newer > 0 || !svc.GetBool("stay_current") || svc.GetString("desired_state") != "running" ||
			(svc.GetString("release") != deps[0].GetString("from_release") && svc.GetString("release") != rel.Id) {
			rel.Set("status", "failed")
			rel.Set("error", "Automatic runtime upgrade superseded or Stay Current disabled.")
			if err := tx.Save(rel); err != nil {
				return err
			}
			return retireReleaseDatasets(tx, svc.Id)
		}
		return setRelease(tx, svc.Id, rel)
	})
	return true, err
}

// Only attempted dispatch failures reach this path; eligibility/waiting ticks don't.
func runtimeUpgradeFailure(app core.App, svc *core.Record) error {
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		return nil
	}
	rv, err := latestReadyRuntimeVersion(app, svc.GetString("runtime"), tierPool(app, tier))
	if err != nil {
		return nil
	}
	return writeActivity(app, activityEvent{Namespace: svc.GetString("namespace"), Source: "runtime_upgrade", OperationKey: svc.Id + ":" + svc.GetString("release") + ":" + rv.Id + ":failed", Action: "service.runtime_upgrade_requested", ActorKind: "system", ActorID: "runtime_upgrader", ActorLabel: "Automatic runtime upgrade", ResourceType: "service", ResourceID: svc.Id, ResourceName: activityLabel(svc), Result: "failed", ErrorCode: "dispatch_failed", Details: map[string]any{"from_release": svc.GetString("release"), "new_version": rv.GetInt("version")}})
}
