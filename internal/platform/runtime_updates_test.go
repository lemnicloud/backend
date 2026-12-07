package platform

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func nextRuntime(t *testing.T, app core.App, current *core.Record, status string) *core.Record {
	t.Helper()
	old, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	return mustCreate(t, app, "runtime_versions", map[string]any{
		"runtime": old.GetString("runtime"), "pool": old.GetString("pool"),
		"version": old.GetInt("version") + 1, "definition_hash": "updated", "status": status,
	})
}

func saveRecord(t *testing.T, app core.App, r *core.Record, fields map[string]any) {
	t.Helper()
	for f, v := range fields {
		r.Set(f, v)
	}
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
}

func TestStayCurrentRefreshesApplicationEntrypoint(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	saveRecord(t, app, rt, map[string]any{"application": true, "entrypoint": "/usr/local/bin/angelbase-app"})
	if svc, err = app.FindRecordById("services", svc.Id); err != nil {
		t.Fatal(err)
	}
	upgraded, err := upgradeServiceRuntime(app, svc)
	if err != nil || !upgraded {
		t.Fatalf("upgrade: %v %v", upgraded, err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.Id == current.Id || rel.GetString("entrypoint") != "/usr/local/bin/angelbase-app" {
		t.Fatalf("application release used %v", rel.FieldsData())
	}
	if rel.GetString("runtime_version") != current.GetString("runtime_version") {
		t.Fatalf("refresh changed the runtime version: %v", rel.FieldsData())
	}
}

func TestStayCurrentPinsDeployedCodeAndBuildSettings(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "api", "go build -o server")
	saveRecord(t, app, current, map[string]any{"entrypoint": "./server", "ref": "main", "compiled": true, "target_binary": "server"})
	saveRecord(t, app, svc, map[string]any{"stay_current": true, "ref": "unreleased", "root_dir": "draft", "build_script": "echo draft", "entrypoint": "./draft"})
	rv := nextRuntime(t, app, current, "ready")
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.Id == current.Id || rel.GetString("runtime_version") != rv.Id || pinnedCommit(rel) != current.GetString("commit_sha") {
		t.Fatalf("wrong runtime or source: %v", rel.FieldsData())
	}
	if rel.GetString("entrypoint") != "./server" || rel.GetString("build_script") != "go build -o server" || !rel.GetBool("compiled") || rel.GetString("target_binary") != "server" {
		t.Fatalf("used draft build settings: %v", rel.FieldsData())
	}
	snap := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if snap.RootDir != "api" || snap.Commit != current.GetString("commit_sha") || snap.ReuseTree != "" {
		t.Fatalf("wrong build snapshot: %+v", snap)
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).Id != rel.Id {
		t.Fatal("duplicated an active upgrade")
	}
	// A failed build leaves the old release active and is not retried every minute.
	saveRecord(t, app, rel, map[string]any{"status": "failed", "error": "build failed"})
	if err := updateDeployments(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("services", svc.Id)
	if fresh.GetString("release") != current.Id || newestRelease(t, app, svc.Id).Id != rel.Id {
		t.Fatal("failed upgrade changed the current release or was retried")
	}
	// The next runtime version gets a new attempt.
	rv2 := nextRuntime(t, app, rel, "ready")
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).GetString("runtime_version") != rv2.Id {
		t.Fatal("did not attempt a newer runtime")
	}
}

func TestStayCurrentPreservesDeployedEditorAfterEnvRelease(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"repo_url": "", "source_filename": "server.ts", "source_code": "draft", "stay_current": true})
	saveRecord(t, app, current, map[string]any{"source_filename": "server.ts", "source_code": "deployed", "commit_sha": editorCommit("server.ts", "deployed")})
	if _, err := envRelease(app, svc.Id, "", []string{"MODE"}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("services", svc.Id)
	current, _ = app.FindRecordById("releases", fresh.GetString("release"))
	nextRuntime(t, app, current, "ready")
	// No active deploy should be overridden. Complete the env rollout first.
	deps, _ := app.FindAllRecords("deployments", dbx.HashExp{"service": svc.Id})
	for _, d := range deps {
		saveRecord(t, app, d, map[string]any{"status": "succeeded"})
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	source, err := sealedValue(app, rel, "source_code")
	if err != nil || source != "deployed" || rel.GetString("source_filename") != "server.ts" {
		t.Fatalf("editor source: %q, %v", source, err)
	}
}

func TestStayCurrentEligibility(t *testing.T) {
	for _, scenario := range []string{"off", "stopped", "zero", "never-deployed", "busy", "building", "failed", "other-pool", "older", "offline"} {
		t.Run(scenario, func(t *testing.T) {
			app, svc, current, runner := reuseFixture(t, "/", "")
			saveRecord(t, app, svc, map[string]any{"stay_current": true})
			rv := nextRuntime(t, app, current, "ready")
			switch scenario {
			case "off":
				saveRecord(t, app, svc, map[string]any{"stay_current": false})
			case "stopped":
				saveRecord(t, app, svc, map[string]any{"desired_state": "stopped"})
			case "zero":
				saveRecord(t, app, svc, map[string]any{"cell_count": 0})
			case "never-deployed":
				saveRecord(t, app, svc, map[string]any{"release": ""})
			case "busy":
				mustCreate(t, app, "deployments", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "release": current.Id, "kind": "deploy", "status": "checking_out"})
			case "building", "failed":
				saveRecord(t, app, rv, map[string]any{"status": scenario})
			case "other-pool":
				pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "other", "cpu_overcommit": 1, "memory_overcommit": 1})
				saveRecord(t, app, rv, map[string]any{"pool": pool.Id})
			case "older":
				old, _ := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
				saveRecord(t, app, old, map[string]any{"version": 3})
			case "offline":
				saveRecord(t, app, runner, map[string]any{"last_heartbeat": "2020-01-01 00:00:00.000Z"})
			}
			if err := reconcileRuntimeUpdates(app); err != nil {
				t.Fatal(err)
			}
			if newestRelease(t, app, svc.Id).Id != current.Id {
				t.Fatal("ineligible service upgraded")
			}
		})
	}
}

func TestStayCurrentApplication(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	rt, _ := app.FindRecordById("runtimes", svc.GetString("runtime"))
	saveRecord(t, app, rt, map[string]any{"application": true, "entrypoint": "/usr/local/bin/app", "default_port": 3000})
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	rv := nextRuntime(t, app, current, "ready")
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	fresh, _ := app.FindRecordById("services", svc.Id)
	if fresh.GetString("release") != rel.Id || rel.GetString("runtime_version") != rv.Id || rel.GetString("dataset") != "none" || rel.GetString("status") != "ready" {
		t.Fatalf("application upgrade: %v", rel.FieldsData())
	}
}

func TestStayCurrentAPIAndEnforcement(t *testing.T) {
	f := newBranchFixture(t)
	path := "/api/collections/services/records/" + f.parent.Id
	res := jsonRequest(t, f.base, "PATCH", path, f.token, `{"stay_current":false}`)
	if res.status != 200 {
		t.Fatalf("opt out: %d %s", res.status, res.body)
	}
	policy := mustCreate(t, f.app, "platform_config", map[string]any{"key": stayCurrentRequiredKey, "scope": "global", "value": false})
	saveRecord(t, f.app, policy, map[string]any{"value": true})
	svc, _ := f.app.FindRecordById("services", f.parent.Id)
	if !svc.GetBool("stay_current") {
		t.Fatal("policy did not persist Stay Current on existing services")
	}
	res = jsonRequest(t, f.base, "PATCH", path, f.token, `{"stay_current":false}`)
	if res.status != 400 || !strings.Contains(string(res.body), "stay_current") {
		t.Fatalf("enforced opt out: %d %s", res.status, res.body)
	}
	res = jsonRequest(t, f.base, "PATCH", path, f.token, `{"entrypoint":"./changed"}`)
	if res.status != 200 {
		t.Fatalf("unrelated update blocked: %d %s", res.status, res.body)
	}
	res = jsonRequest(t, f.base, "GET", "/api/platform/info", f.token, "")
	if res.status != 200 || !strings.Contains(string(res.body), `"stay_current_required":true`) {
		t.Fatalf("policy info: %d %s", res.status, res.body)
	}
	// Editor services avoid any network repository probe in this API test.
	body := fmt.Sprintf(`{"namespace":%q,"name":"new-editor","type":"worker","runtime":%q,"tier":%q,"source_filename":"main.go","source_code":"package main","entrypoint":"go run main.go"}`, svc.GetString("namespace"), svc.GetString("runtime"), svc.GetString("tier"))
	res = jsonRequest(t, f.base, "POST", "/api/collections/services/records", f.token, body)
	if res.status != 200 || !strings.Contains(string(res.body), `"stay_current":true`) {
		t.Fatalf("default: %d %s", res.status, res.body)
	}
	res = jsonRequest(t, f.base, "POST", "/api/collections/services/records", f.token, strings.TrimSuffix(strings.Replace(body, "new-editor", "other-editor", 1), "}")+`,"stay_current":false}`)
	if res.status != 400 || !strings.Contains(string(res.body), "stay_current") {
		t.Fatalf("create false allowed: %d %s", res.status, res.body)
	}
	saveRecord(t, f.app, policy, map[string]any{"value": false})
	svc, _ = f.app.FindRecordById("services", svc.Id)
	if !svc.GetBool("stay_current") {
		t.Fatal("disabling enforcement undid saved preferences")
	}
	res = jsonRequest(t, f.base, "PATCH", path, f.token, `{"stay_current":false}`)
	if res.status != 200 {
		t.Fatalf("could not opt out after enforcement disabled: %d %s", res.status, res.body)
	}
	res = jsonRequest(t, f.base, "POST", "/api/collections/services/records", f.token, strings.Replace(body, "new-editor", "default-editor", 1))
	if res.status != 200 || !strings.Contains(string(res.body), `"stay_current":true`) {
		t.Fatalf("unenforced default: %d %s", res.status, res.body)
	}
}

func TestStayCurrentWaitsForRuntimeReadyReport(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	rv := nextRuntime(t, app, current, "building")
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).Id != current.Id {
		t.Fatal("upgraded before runtime ready")
	}
	if err := applyRuntimeVersionStatus(context.Background(), app, runner.Id, rv, RuntimeVersionStatus{Status: "ready"}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("runtime_version") != rv.Id {
		t.Fatal("ready runtime did not start Stay Current")
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).Id != rel.Id {
		t.Fatal("Stay Current queued a second upgrade for the same runtime")
	}
	rel = newestRelease(t, app, svc.Id)
	if rel.GetString("runtime_version") != rv.Id {
		t.Fatal("ready runtime not picked up")
	}
	// The existing reporting flow still rolls the pinned release normally.
	if err := applyReleaseStatus(context.Background(), app, rel, api.ReleaseStatus{Status: "ready", CommitSHA: current.GetString("commit_sha")}); err != nil {
		t.Fatal(err)
	}
}

func TestStayCurrentQueueLimitAndLatestVersion(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	first := nextRuntime(t, app, current, "ready")
	copy := current.Clone()
	copy.Set("runtime_version", first.Id)
	second := nextRuntime(t, app, copy, "ready")
	for i := 0; i < 4; i++ {
		other := mustCreate(t, app, "services", map[string]any{
			"namespace": svc.GetString("namespace"), "name": fmt.Sprintf("queued-%d", i), "type": "worker",
			"repo_url": "https://git.example.com/hello.git", "runtime": svc.GetString("runtime"),
			"entrypoint": "./server", "tier": svc.GetString("tier"), "stay_current": true,
		})
		rel := mustCreate(t, app, "releases", map[string]any{
			"namespace": svc.GetString("namespace"), "service": other.Id, "version": 1,
			"runtime_version": current.GetString("runtime_version"), "runner": current.GetString("runner"),
			"status": "ready", "commit_sha": current.GetString("commit_sha"), "root_dir": "/", "entrypoint": "./server",
		})
		if err := setRelease(app, other.Id, rel); err != nil {
			t.Fatal(err)
		}
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	deps, err := app.FindAllRecords("deployments", dbx.HashExp{"kind": "upgrade"})
	if err != nil || len(deps) != 4 {
		t.Fatalf("automatic concurrency: %d, %v", len(deps), err)
	}
	for _, dep := range deps {
		rel, _ := app.FindRecordById("releases", dep.GetString("release"))
		if rel.GetString("runtime_version") != second.Id {
			t.Fatal("did not coalesce to latest version")
		}
		saveRecord(t, app, rel, map[string]any{"status": "failed"})
		if err := updateDeployments(app, dep.GetString("service")); err != nil {
			t.Fatal(err)
		}
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("deployments", dbx.HashExp{"kind": "upgrade"}); n != 5 {
		t.Fatalf("queue did not advance: %d", n)
	}
}

func TestStayCurrentYieldsToChangesDuringBuild(t *testing.T) {
	for _, change := range []string{"manual", "opt-out", "stopped"} {
		t.Run(change, func(t *testing.T) {
			app, svc, current, _ := reuseFixture(t, "/", "")
			saveRecord(t, app, svc, map[string]any{"stay_current": true})
			nextRuntime(t, app, current, "ready")
			if err := reconcileRuntimeUpdates(app); err != nil {
				t.Fatal(err)
			}
			automatic := newestRelease(t, app, svc.Id)
			svc, _ = app.FindRecordById("services", svc.Id)
			switch change {
			case "manual":
				if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
					t.Fatal(err)
				}
			case "opt-out":
				saveRecord(t, app, svc, map[string]any{"stay_current": false})
			case "stopped":
				saveRecord(t, app, svc, map[string]any{"desired_state": "stopped"})
			}
			if err := applyReleaseStatus(context.Background(), app, automatic, api.ReleaseStatus{Status: "ready", CommitSHA: current.GetString("commit_sha")}); err != nil {
				t.Fatal(err)
			}
			svc, _ = app.FindRecordById("services", svc.Id)
			if svc.GetString("release") != current.Id {
				t.Fatal("automatic deployment took over after a user change")
			}
			deps, _ := app.FindAllRecords("deployments", dbx.HashExp{"release": automatic.Id})
			if len(deps) != 1 || deps[0].GetString("status") != "failed" {
				t.Fatal("superseded automatic deployment remained in flight")
			}
		})
	}
}

func TestStayCurrentUsesCopiedRuntimeAfterVersionDeleted(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	old, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	rv := nextRuntime(t, app, current, "ready")
	saveRecord(t, app, rv, map[string]any{"runtime_version": "1.4.5"})
	saveRecord(t, app, current, map[string]any{
		"runtime": old.GetString("runtime"), "pool": old.GetString("pool"),
		"runtime_version_number": old.GetInt("version"), "runtime_version": "",
	})
	if err := app.Delete(old); err != nil {
		t.Fatal(err)
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("runtime_version") != rv.Id || rel.GetString("runtime") != rv.GetString("runtime") || rel.GetString("pool") != rv.GetString("pool") || rel.GetInt("runtime_version_number") != rv.GetInt("version") || rel.GetString("runtime_version_string") != "1.4.5" {
		t.Fatalf("copied pin not used: %v", rel.FieldsData())
	}
}

// A queued version records the runtime's own version it is built with.
func TestQueuedVersionRecordsRuntimeVersion(t *testing.T) {
	app, _, current, _ := reuseFixture(t, "/", "")
	old, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", old.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	saveRecord(t, app, rt, map[string]any{"version": "1.4.5"})
	versions, err := app.FindRecordsByFilter("runtime_versions", "runtime = {:r} && status = 'queued'", "-version", 1, 0, dbx.Params{"r": rt.Id})
	if err != nil || len(versions) != 1 || versions[0].GetString("runtime_version") != "1.4.5" {
		t.Fatalf("queued version: %v %v", versions, err)
	}
}

func TestStayCurrentRecoversBlankRelease(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	old, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	rv := nextRuntime(t, app, current, "ready")
	saveRecord(t, app, current, map[string]any{
		"runtime_version": "", "runtime": "", "pool": "", "runtime_version_number": 0,
	})
	if err := app.Delete(old); err != nil {
		t.Fatal(err)
	}
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).GetString("runtime_version") != rv.Id {
		t.Fatal("blank release was not recovered")
	}
}

func TestStayCurrentSkipsCopiedRuntimeChange(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "")
	saveRecord(t, app, svc, map[string]any{"stay_current": true})
	old, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	nextRuntime(t, app, current, "ready")
	other := mustCreate(t, app, "runtimes", map[string]any{
		"name": "other", "base_packages": []string{"FreeBSD-set-minimal-jail"},
		"pools": []string{old.GetString("pool")}, "enabled": true,
	})
	saveRecord(t, app, current, map[string]any{
		"runtime_version": "", "runtime": other.Id, "pool": old.GetString("pool"),
		"runtime_version_number": old.GetInt("version"),
	})
	if err := reconcileRuntimeUpdates(app); err != nil {
		t.Fatal(err)
	}
	if newestRelease(t, app, svc.Id).Id != current.Id {
		t.Fatal("upgraded onto a different runtime")
	}
}
