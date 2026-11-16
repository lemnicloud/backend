package platform

import (
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestCleanTargetBinary(t *testing.T) {
	got, msg := cleanTargetBinary("./bin/server")
	if msg != "" || got != "bin/server" {
		t.Fatalf("clean = %q %q", got, msg)
	}
	for _, bad := range []string{"", "/bin/server", "../x", "a/../../b", `a\b`, "foo/../..", "."} {
		if _, msg := cleanTargetBinary(bad); msg == "" {
			t.Errorf("accepted %q", bad)
		}
	}
	if under := binaryUnderSrv("api", "bin/server"); under != "api/bin/server" {
		t.Fatalf("under = %q", under)
	}
	if !pathsOverlap("api/bin/server", "api") || pathsOverlap("binary", "bin") {
		t.Fatal("overlap")
	}
}

func TestCompiledService(t *testing.T) {
	app := newApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	svc, _ = app.FindRecordById("services", svc.Id)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	hash := rt.GetString("definition_hash")
	before, err := app.CountRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("compiled", true)
	svc.Set("target_binary", "bin/server")
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "compiled binary") {
		t.Fatalf("non-compiled runtime accepted a binary: %v", err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)

	rt.Set("compiled_default", true)
	rt.Set("target_binary_example", "bin/server")
	rt.Set("target_binary_example_editor", "server")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	rt, _ = app.FindRecordById("runtimes", rt.Id)
	if rt.GetString("definition_hash") != hash {
		t.Fatal("presentation fields changed the definition hash")
	}
	if n, _ := app.CountRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id}); n != before {
		t.Fatal("presentation fields queued a runtime build")
	}

	svc.Set("compiled", true)
	svc.Set("target_binary", "/bin/server")
	if err := app.Save(svc); err == nil {
		t.Fatal("absolute path accepted")
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("compiled", true)
	svc.Set("target_binary", "./bin/server")
	svc.Set("root_dir", "api")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if !svc.GetBool("compiled") || svc.GetString("target_binary") != "bin/server" {
		t.Fatalf("stored = %v %q", svc.GetBool("compiled"), svc.GetString("target_binary"))
	}

	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	if _, err := create(t, app, "volumes", map[string]any{
		"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "apidata",
		"size_mb": 64, "service": svc.Id, "mount_path": "api",
	}); err == nil || !strings.Contains(err.Error(), "on a volume") {
		t.Fatalf("volume on the binary: %v", err)
	}
	vol := mustCreate(t, app, "volumes", map[string]any{
		"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "otherdata",
		"size_mb": 64, "service": svc.Id, "mount_path": "data",
	})
	svc.Set("root_dir", "")
	svc.Set("target_binary", "data/server")
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "on a volume") {
		t.Fatalf("binary on the volume: %v", err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetString("target_binary") != "bin/server" {
		t.Fatalf("refused save stored %q", svc.GetString("target_binary"))
	}

	svc.Set("compiled", false)
	svc.Set("target_binary", "bin/left")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetBool("compiled") || svc.GetString("target_binary") != "" {
		t.Fatalf("unchecked left %q", svc.GetString("target_binary"))
	}
	_ = vol

	svc.Set("compiled", true)
	svc.Set("target_binary", "bin/server")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	v, _ := app.FindFirstRecordByData("runtime_versions", "runtime", rt.Id)
	v.Set("status", "ready")
	if err := app.Save(v); err != nil {
		t.Fatal(err)
	}
	if _, err := startDeploy(app, svc, deployOptions{}); err != nil {
		t.Fatal(err)
	}
	rows, err := app.FindAllRecords("releases", dbx.HashExp{"service": svc.Id})
	if err != nil {
		t.Fatal(err)
	}
	var queued string
	for _, row := range rows {
		if row.GetInt("version") > rel.GetInt("version") {
			queued = row.Id
			if !row.GetBool("compiled") || row.GetString("target_binary") != "bin/server" || row.GetString("status") != "queued" {
				t.Fatalf("deploy release = %v", row.FieldsData())
			}
		}
	}
	if queued == "" {
		t.Fatal("no deploy release")
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range snap.Releases {
		if r.ID != queued {
			continue
		}
		found = true
		if !r.Compiled || r.TargetBinary != "bin/server" || r.RootDir != "api" {
			t.Fatalf("snapshot = %+v", r)
		}
	}
	if !found {
		t.Fatal("snapshot omitted the compiled release")
	}

	current, _ := app.FindRecordById("releases", queued)
	if err := setRelease(app, svc.Id, current); err != nil {
		t.Fatal(err)
	}
	if _, err := envRelease(app, svc.Id, "", []string{"GREETING"}); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	envRel, _ := app.FindRecordById("releases", svc.GetString("release"))
	if envRel.GetString("dataset") != "none" || envRel.GetString("tree") != queued || !envRel.GetBool("compiled") || envRel.GetString("target_binary") != "bin/server" {
		t.Fatalf("env release dataset %q tree %q compiled %v path %q", envRel.GetString("dataset"), envRel.GetString("tree"), envRel.GetBool("compiled"), envRel.GetString("target_binary"))
	}
}
