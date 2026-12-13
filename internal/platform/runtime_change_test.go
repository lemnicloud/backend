package platform

import (
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// runtimeChangeFixture has a tier on one pool, an on-demand runtime built for it, a second
// runtime that is too, and a web service on the first. The namespace can afford a volume.
func runtimeChangeFixture(t *testing.T) (app *tests.TestApp, svc, current, next, pool *core.Record) {
	t.Helper()
	app = newApp(t)
	pool = mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.5, "memory_mb": 512, "enabled": true, "public": true})
	base := []string{"FreeBSD-set-minimal-jail"}
	current = mustCreate(t, app, "runtimes", map[string]any{"name": "node24", "base_packages": base, "pools": []string{pool.Id}, "enabled": true, "ondemand": true})
	next = mustCreate(t, app, "runtimes", map[string]any{"name": "bun", "base_packages": base, "pools": []string{pool.Id}, "enabled": true, "ondemand": true})
	runner := mustCreate(t, app, "runners", map[string]any{"name": "vm1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	u, _ := newUser(t, app, "ivy")
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", u.Id)
	ns.Set("credits", 1e12)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	svc = mustCreate(t, app, "services", map[string]any{
		"namespace": ns.Id, "name": "hello", "type": "web", "repo_url": "https://git.example.com/hello.git",
		"runtime": current.Id, "entrypoint": "./bin/hello", "tier": tier.Id, "cell_count": 1,
	})
	return app, svc, current, next, pool
}

func TestServiceChangesRuntime(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	next := mustCreate(t, app, "runtimes", map[string]any{
		"name": "bun", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{tierPool(app, tier)}, "enabled": true,
	})
	built := rel.GetString("runtime_version")

	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", next.Id)
	if err := app.Save(svc); err != nil {
		t.Fatalf("service didn't change runtime: %v", err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetString("runtime") != next.Id {
		t.Fatalf("service is on %q, not %q", svc.GetString("runtime"), next.Id)
	}
	// Everything else stays as it was: the name, the source and the commands.
	if svc.GetString("name") != "hello" || svc.GetString("entrypoint") != "./bin/hello" || svc.GetInt("port") != 3000 || svc.GetString("ref") != "master" {
		t.Fatalf("the change lost a setting: %+v", svc)
	}
	// The release the cells run keeps the runtime version it was built on.
	rel, _ = app.FindRecordById("releases", rel.Id)
	if rel.GetString("runtime_version") != built {
		t.Fatalf("the change moved the release to %q", rel.GetString("runtime_version"))
	}
}

func TestServiceRuntimeNeverApplications(t *testing.T) {
	app, svc, current, _, pool := runtimeChangeFixture(t)
	appRuntime := mustCreate(t, app, "runtimes", map[string]any{
		"name": "wordpress", "application": true, "entrypoint": "/usr/local/bin/wordpress", "default_port": 8080,
		"base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})

	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", appRuntime.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "can't change to an application") {
		t.Fatalf("a service became an application: %v", err)
	}

	ns := svc.GetString("namespace")
	appSvc := mustCreate(t, app, "services", map[string]any{
		"namespace": ns, "name": "blog", "runtime": appRuntime.Id, "tier": svc.GetString("tier"), "cell_count": 1,
	})
	appSvc, _ = app.FindRecordById("services", appSvc.Id)
	appSvc.Set("runtime", current.Id)
	if err := app.Save(appSvc); err == nil || !strings.Contains(err.Error(), "application's runtime can't be changed") {
		t.Fatalf("an application left its runtime: %v", err)
	}
}

func TestServiceRuntimeOnDemandNeedsSupport(t *testing.T) {
	app, svc, _, _, pool := runtimeChangeFixture(t)
	plain := mustCreate(t, app, "runtimes", map[string]any{
		"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})

	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("ondemand", true)
	if err := app.Save(svc); err != nil {
		t.Fatalf("On-demand didn't stay on: %v", err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", plain.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "On-demand requires") {
		t.Fatalf("an On-demand service moved to a runtime without it: %v", err)
	}
}

func TestServiceRuntimeNeverNeedsAVolume(t *testing.T) {
	app, svc, _, _, pool := runtimeChangeFixture(t)
	original := svc.GetString("runtime")
	workerd := mustCreate(t, app, "runtimes", map[string]any{
		"name": "workerd", "display_name": "Workerd", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id},
		"enabled": true, "required_mount_path": ".wrangler",
	})

	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", workerd.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "can't change to it") {
		t.Fatalf("a service changed to a runtime that needs a volume: %v", err)
	}

	// A service already on it can't leave.
	if _, err := app.DB().NewQuery("UPDATE services SET runtime = {:r} WHERE id = {:id}").Bind(map[string]any{"r": workerd.Id, "id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", original)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "can't change runtime") {
		t.Fatalf("a service left a runtime that needs a volume: %v", err)
	}
}

// The console's runtime cards show the version a deploy would run: the newest ready
// build for the model's pool, and nothing while the runtime has none.
func TestModelsListRuntimeVersions(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "bun", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})
	mustCreate(t, app, "tiers", map[string]any{"name": "x1", "pool": pool.Id, "cpu": 0.5, "memory_mb": 512, "enabled": true, "public": true})
	// A new runtime queues its first build; the test makes its own versions.
	queued, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range queued {
		if err := app.Delete(v); err != nil {
			t.Fatal(err)
		}
	}
	versions := func() string {
		t.Helper()
		models, err := ListModels(app)
		if err != nil {
			t.Fatal(err)
		}
		if len(models) != 1 || len(models[0].Runtimes) != 1 {
			t.Fatalf("models = %+v", models)
		}
		return models[0].Runtimes[0].Version
	}
	if v := versions(); v != "" {
		t.Fatalf("version without a build: %q", v)
	}
	mustCreate(t, app, "runtime_versions", map[string]any{"runtime": rt.Id, "pool": pool.Id, "version": 2, "status": "building", "runtime_version": "1.4.6"})
	if v := versions(); v != "" {
		t.Fatalf("a building version was offered: %q", v)
	}
	mustCreate(t, app, "runtime_versions", map[string]any{"runtime": rt.Id, "pool": pool.Id, "version": 1, "status": "ready", "runtime_version": "1.4.5"})
	if v := versions(); v != "1.4.5" {
		t.Fatalf("version = %q", v)
	}
	mustCreate(t, app, "runtime_versions", map[string]any{"runtime": rt.Id, "pool": pool.Id, "version": 3, "status": "ready", "runtime_version": "1.5.0"})
	if v := versions(); v != "1.5.0" {
		t.Fatalf("the older ready version won: %q", v)
	}
}

func TestServiceRuntimeChangeIsLogged(t *testing.T) {
	_, svc, current, next, _ := runtimeChangeFixture(t)
	before := activityState(svc)
	svc.Set("runtime", next.Id)
	changes := activityChanges(before, activityState(svc))
	if fields, _ := changes["fields"].([]string); !slices.Contains(fields, "runtime") {
		t.Fatalf("the change wasn't recorded: %v", changes)
	}
	values, _ := changes["changes"].(map[string]any)["runtime"].(map[string]any)
	if values["from"] != current.Id || values["to"] != next.Id {
		t.Fatalf("the change was recorded as %v", values)
	}
}

func BenchmarkListModelsHistory(b *testing.B) {
	app := newApp(b)
	pool := mustCreate(b, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(b, app, "runtimes", map[string]any{"name": "bun", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})
	mustCreate(b, app, "tiers", map[string]any{"name": "x1", "pool": pool.Id, "cpu": 0.5, "memory_mb": 512, "enabled": true, "public": true})
	for n := 2; n <= 501; n++ {
		mustCreate(b, app, "runtime_versions", map[string]any{"runtime": rt.Id, "pool": pool.Id, "version": n, "status": "ready", "runtime_version": "1.5.0"})
	}
	b.ReportAllocs()
	for b.Loop() {
		models, err := ListModels(app)
		if err != nil || len(models) != 1 || models[0].Runtimes[0].Version != "1.5.0" {
			b.Fatalf("models = %+v, error = %v", models, err)
		}
	}
}
