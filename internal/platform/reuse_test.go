package platform

import (
	"context"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
)

func TestStoredRoot(t *testing.T) {
	if storedRoot("") != "/" || storedRoot("/") != "/" || storedRoot(" /api/ ") != "api" {
		t.Fatalf("stored root = %q %q %q", storedRoot(""), storedRoot("/"), storedRoot(" /api/ "))
	}
	if _, ok := knownRoot(""); ok {
		t.Fatal("an empty directory is unknown")
	}
	if got, ok := knownRoot("/"); !ok || got != "/" {
		t.Fatalf("known / = %q %v", got, ok)
	}
}

func reuseFixture(t *testing.T, root, script string) (*tests.TestApp, *core.Record, *core.Record, *core.Record) {
	t.Helper()
	app := newApp(t)
	svc, current, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ver, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	ver.Set("status", "ready")
	if err := app.Save(ver); err != nil {
		t.Fatal(err)
	}
	current.Set("root_dir", root)
	current.Set("build_script", script)
	current.Set("dataset", "keep")
	current.Set("tree", current.Id)
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	if svc, err = app.FindRecordById("services", svc.Id); err != nil {
		t.Fatal(err)
	}
	svc.Set("build_script", script)
	if root == "/" {
		svc.Set("root_dir", "")
	} else {
		svc.Set("root_dir", root)
	}
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, current); err != nil {
		t.Fatal(err)
	}
	if svc, err = app.FindRecordById("services", svc.Id); err != nil {
		t.Fatal(err)
	}
	if current, err = app.FindRecordById("releases", current.Id); err != nil {
		t.Fatal(err)
	}
	return app, svc, current, runner
}

func newestRelease(t *testing.T, app core.App, serviceID string) *core.Record {
	t.Helper()
	rows, err := app.FindRecordsByFilter("releases", "service = {:s}", "-version", 1, 0, dbx.Params{"s": serviceID})
	if err != nil || len(rows) == 0 {
		t.Fatalf("newest release: %v", err)
	}
	return rows[0]
}

func reuseOnSnapshot(t *testing.T, app core.App, runnerID, releaseID string) api.Release {
	t.Helper()
	snap, err := snapshot(app, runnerID)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range snap.Releases {
		if rel.ID == releaseID {
			return rel
		}
	}
	t.Fatal("snapshot omitted the release")
	return api.Release{}
}

func TestReuseSameCommit(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "make")
	if _, err := envRelease(app, svc.Id, "", []string{"GREETING"}); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	envRel, _ := app.FindRecordById("releases", svc.GetString("release"))
	if envRel.GetString("root_dir") != "/" || envRel.GetString("dataset") != "none" || envRel.GetString("tree") != current.Id {
		t.Fatalf("env release root %q dataset %q tree %q", envRel.GetString("root_dir"), envRel.GetString("dataset"), envRel.GetString("tree"))
	}
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("status") != "queued" || rel.GetString("root_dir") != "/" || rel.GetString("reason") != "deploy" {
		t.Fatalf("deploy release = %v", rel.FieldsData())
	}
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "abc123" || got.ReuseTree != current.Id {
		t.Fatalf("reuse commit %q tree %q", got.ReuseCommit, got.ReuseTree)
	}
}

func TestReuseChangedScript(t *testing.T) {
	app, svc, _, runner := reuseFixture(t, "/", "make")
	svc.Set("build_script", "make clean")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "" || got.ReuseTree != "" || rel.GetString("build_script") != "make clean" {
		t.Fatalf("script change reused %q / %q", got.ReuseCommit, got.ReuseTree)
	}
}

func TestReuseChangedDirectory(t *testing.T) {
	app, svc, _, runner := reuseFixture(t, "api", "make")
	svc.Set("root_dir", "")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("root_dir") != "/" {
		t.Fatalf("stored root %q", rel.GetString("root_dir"))
	}
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "" {
		t.Fatalf("directory change reused %q", got.ReuseCommit)
	}
}

func TestReuseNewRuntime(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "make")
	ver, err := app.FindRecordById("runtime_versions", current.GetString("runtime_version"))
	if err != nil {
		t.Fatal(err)
	}
	newer := mustCreate(t, app, "runtime_versions", map[string]any{
		"runtime": ver.GetString("runtime"), "pool": ver.GetString("pool"), "version": ver.GetInt("version") + 1,
		"status": "ready", "definition_hash": "newer", "snapshot": "templates/x/v2@ready", "built_by": runner.Id,
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("runtime_version") != newer.Id {
		t.Fatalf("runtime %s, want %s", rel.GetString("runtime_version"), newer.Id)
	}
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "" {
		t.Fatal("a new runtime version reused the old tree")
	}
}

func TestReuseUnknownRoot(t *testing.T) {
	app, svc, _, runner := reuseFixture(t, "", "make")
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("root_dir") != "/" {
		t.Fatalf("stored root %q", rel.GetString("root_dir"))
	}
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "" {
		t.Fatal("a release with no stored directory was reused")
	}
}

func TestReuseEditorFile(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "")
	code := "console.log('hello')\n"
	svc.Set("repo_url", "")
	svc.Set("source_filename", "server.js")
	svc.Set("source_code", code)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	current.Set("commit_sha", editorCommit("server.js", code))
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	dep, err := startDeploy(app, svc, deployOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("status") != "ready" || rel.GetString("dataset") != "none" || rel.GetString("tree") != current.Id || rel.GetString("reason") != "deploy" {
		t.Fatalf("editor reuse = %v", rel.FieldsData())
	}
	if rel.GetString("commit_sha") != editorCommit("server.js", code) {
		t.Fatalf("commit %s", rel.GetString("commit_sha"))
	}
	if dep.GetString("status") != "rolling_out" || !strings.Contains(dep.GetString("events"), reuseBuildMessage) || dep.GetString("from_release") != current.Id {
		t.Fatalf("deployment = %v", dep.FieldsData())
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	for _, sent := range snap.Releases {
		if sent.ID == rel.Id {
			t.Fatal("an unchanged editor file was sent to the runner")
		}
	}
}

func TestReuseEditorFileChanged(t *testing.T) {
	app, svc, current, runner := reuseFixture(t, "/", "")
	svc.Set("repo_url", "")
	svc.Set("source_filename", "server.js")
	svc.Set("source_code", "console.log('hello')\n")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	current.Set("commit_sha", editorCommit("server.js", "console.log('hello')\n"))
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("source_code", "console.log('bye')\n")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if rel.GetString("status") != "queued" {
		t.Fatalf("changed editor file status %s", rel.GetString("status"))
	}
	got := reuseOnSnapshot(t, app, runner.Id, rel.Id)
	if got.ReuseCommit != "" {
		t.Fatal("a changed editor file reused the old tree")
	}
}

func TestReuseReport(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "make")
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if err := applyReleaseStatus(context.Background(), app, rel, api.ReleaseStatus{Status: "ready", CommitSHA: "abc123", DatasetGone: true}); err != nil {
		t.Fatal(err)
	}
	rel, _ = app.FindRecordById("releases", rel.Id)
	if rel.GetString("status") != "ready" || rel.GetString("dataset") != "none" || rel.GetString("tree") != current.Id {
		t.Fatalf("reused release status %s dataset %s tree %s", rel.GetString("status"), rel.GetString("dataset"), rel.GetString("tree"))
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetString("release") != rel.Id {
		t.Fatal("the service did not roll onto the reused release")
	}
	deps, err := app.FindAllRecords("deployments", dbx.HashExp{"release": rel.Id})
	if err != nil || len(deps) != 1 {
		t.Fatalf("deployment: %v %v", deps, err)
	}
	if deps[0].GetString("status") != "rolling_out" || !strings.Contains(deps[0].GetString("events"), reuseBuildMessage) {
		t.Fatalf("deployment = %v", deps[0].FieldsData())
	}
}

func TestReuseReportMismatch(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "make")
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if err := applyReleaseStatus(context.Background(), app, rel, api.ReleaseStatus{Status: "ready", CommitSHA: "ffffffffffffffff", DatasetGone: true}); err != nil {
		t.Fatal(err)
	}
	rel, _ = app.FindRecordById("releases", rel.Id)
	if rel.GetString("status") != "failed" || rel.GetString("dataset") != "gone" || !strings.Contains(rel.GetString("error"), "couldn't be reused") {
		t.Fatalf("mismatch status %s dataset %s error %s", rel.GetString("status"), rel.GetString("dataset"), rel.GetString("error"))
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetString("release") != current.Id {
		t.Fatal("a failed reuse replaced the running release")
	}
}

func TestReuseReportTreeGone(t *testing.T) {
	app, svc, current, _ := reuseFixture(t, "/", "make")
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	current.Set("dataset", "gone")
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	rel := newestRelease(t, app, svc.Id)
	if err := applyReleaseStatus(context.Background(), app, rel, api.ReleaseStatus{Status: "ready", CommitSHA: "abc123", DatasetGone: true}); err != nil {
		t.Fatal(err)
	}
	rel, _ = app.FindRecordById("releases", rel.Id)
	if rel.GetString("status") != "failed" || rel.GetString("dataset") != "gone" {
		t.Fatalf("missing tree status %s dataset %s", rel.GetString("status"), rel.GetString("dataset"))
	}
}
