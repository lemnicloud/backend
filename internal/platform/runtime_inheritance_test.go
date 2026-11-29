package platform

import (
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestUpstreamVersionQueuesRuntimeBuild(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "amd64", "cpu_overcommit": 1, "memory_overcommit": 1})
	rt := mustCreate(t, app, "runtimes", map[string]any{
		"name": "node24", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	for _, version := range []string{"24.13.0_1", "24.13.0_1"} {
		rt.Set("version", version)
		if err := app.Save(rt); err != nil {
			t.Fatal(err)
		}
		builds, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": rt.Id})
		if err != nil || len(builds) != 2 {
			t.Fatalf("expected two builds after setting version %q, got %d (%v)", version, len(builds), err)
		}
	}
}

func TestRuntimeInheritance(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	other := mustCreate(t, app, "runner_pools", map[string]any{"name": "amd64", "cpu_overcommit": 1, "memory_overcommit": 1})
	base := mustCreate(t, app, "runtimes", map[string]any{
		"name": "base151", "base": true, "freebsd_release": "15.1",
		"base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	if base.GetString("definition_hash") == "" {
		t.Fatal("base has no definition hash")
	}

	legacy := mustCreate(t, app, "runtimes", map[string]any{
		"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	hash := legacy.GetString("definition_hash")
	legacy.Set("service_user", "svc")
	legacy.Set("freebsd_release", "")
	if err := app.Save(legacy); err != nil {
		t.Fatal(err)
	}
	legacy, _ = app.FindRecordById("runtimes", legacy.Id)
	if legacy.GetString("definition_hash") != hash {
		t.Fatal("empty release or the default login changed the definition hash")
	}
	legacy.Set("service_user", "postgres")
	if err := app.Save(legacy); err != nil {
		t.Fatal(err)
	}
	legacy, _ = app.FindRecordById("runtimes", legacy.Id)
	if legacy.GetString("definition_hash") == hash {
		t.Fatal("a custom service user did not change the definition hash")
	}
	hash = legacy.GetString("definition_hash")
	legacy.Set("compiled_default", true)
	legacy.Set("target_binary_example", "bin/server")
	legacy.Set("target_binary_example_editor", "server")
	if err := app.Save(legacy); err != nil {
		t.Fatal(err)
	}
	legacy, _ = app.FindRecordById("runtimes", legacy.Id)
	if legacy.GetString("definition_hash") != hash {
		t.Fatal("compiled examples changed the definition hash")
	}

	child := mustCreate(t, app, "runtimes", map[string]any{
		"name": "node24", "parent": base.Id, "base_packages": []string{"FreeBSD-libexecinfo"},
		"packages": []string{"node24"}, "pools": []string{pool.Id}, "enabled": true,
	})
	childHash := child.GetString("definition_hash")
	child.Set("parent", "")
	child.Set("base_packages", []string{})
	if err := app.Save(child); err == nil {
		t.Fatal("a runtime with no parent accepted an empty base package list")
	}
	child, _ = app.FindRecordById("runtimes", child.Id)
	if child.GetString("definition_hash") != childHash {
		t.Fatal("a refused save changed the stored hash")
	}

	base, _ = app.FindRecordById("runtimes", base.Id)
	baseHash := base.GetString("definition_hash")
	base.Set("packages", []string{"node24"})
	if err := app.Save(base); err != nil {
		t.Fatal(err)
	}
	base, _ = app.FindRecordById("runtimes", base.Id)
	if base.GetString("definition_hash") == baseHash {
		t.Fatal("ports packages on a base did not change the definition hash")
	}
	extra, _ := app.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": base.Id})
	for _, v := range extra {
		if v.GetInt("version") > 1 {
			if err := app.Delete(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	base.Set("compiled_default", true)
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "Leave this empty") {
		t.Fatalf("base accepted compiled_default: %v", err)
	}
	base.Set("compiled_default", false)
	base.Set("setup_commands", []string{"true"})
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "Leave this empty") {
		t.Fatalf("base accepted setup commands: %v", err)
	}
	base, _ = app.FindRecordById("runtimes", base.Id)
	base.Set("requirements", map[string]any{"private_network": true, "services": []any{map[string]any{"runtime": "mariadb"}}})
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "Leave this empty") {
		t.Fatalf("base accepted requirements: %v", err)
	}
	mustCreate(t, app, "runtimes", map[string]any{
		"name": "basefiles", "base": true, "freebsd_release": "15.1",
		"base_packages": []string{"FreeBSD-set-minimal-jail"},
		"files":         []map[string]any{{"path": "/etc/angel.conf", "contents": "ok\n", "mode": "0644"}},
		"pools":         []string{pool.Id}, "enabled": true,
	})
	base, _ = app.FindRecordById("runtimes", base.Id)
	base.Set("base", false)
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "from the start") {
		t.Fatalf("base flag changed: %v", err)
	}
	base, _ = app.FindRecordById("runtimes", base.Id)
	base.Set("pools", []string{})
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "still uses that pool") {
		t.Fatalf("base dropped a child's pool: %v", err)
	}
	base, _ = app.FindRecordById("runtimes", base.Id)
	base.Set("enabled", false)
	if err := app.Save(base); err == nil || !strings.Contains(err.Error(), "still built on this base") {
		t.Fatalf("disabled a base that has a child: %v", err)
	}

	mismatch := core.NewRecord(child.Collection())
	mismatch.Set("name", "elsewhere")
	mismatch.Set("parent", base.Id)
	mismatch.Set("pools", []string{other.Id})
	mismatch.Set("enabled", true)
	if err := app.Save(mismatch); err == nil || !strings.Contains(err.Error(), "isn't built for") {
		t.Fatalf("child accepted a pool the base lacks: %v", err)
	}
	plain := core.NewRecord(child.Collection())
	plain.Set("name", "release-only")
	plain.Set("freebsd_release", "15.1")
	plain.Set("base_packages", []string{"FreeBSD-set-minimal-jail"})
	plain.Set("pools", []string{pool.Id})
	if err := app.Save(plain); err == nil || !strings.Contains(err.Error(), "Set base") {
		t.Fatalf("release without base: %v", err)
	}

	group := mustCreate(t, app, "tier_groups", map[string]any{"name": "general", "pool": pool.Id})
	tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "group": group.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	models, err := ListModels(app)
	if err != nil {
		t.Fatal(err)
	}
	sawRuntime := false
	for _, m := range models {
		for _, rt := range m.Runtimes {
			sawRuntime = true
			if rt.ID == base.Id {
				t.Fatal("models listed a base")
			}
		}
	}
	if !sawRuntime {
		t.Fatal("models dropped the real runtimes")
	}

	user, _ := newUser(t, app, "erin")
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	svc := mustCreate(t, app, "services", map[string]any{
		"namespace": ns.Id, "name": "hello", "type": "web", "repo_url": "https://git.example.com/hello.git",
		"runtime": child.Id, "entrypoint": "./bin/hello", "tier": tier.Id, "cell_count": 1,
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", legacy.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "can't change runtime") {
		t.Fatalf("service changed runtime: %v", err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	onBase := core.NewRecord(svc.Collection())
	onBase.Set("namespace", ns.Id)
	onBase.Set("name", "on-base")
	onBase.Set("type", "web")
	onBase.Set("repo_url", "https://git.example.com/base.git")
	onBase.Set("runtime", base.Id)
	onBase.Set("entrypoint", "./x")
	onBase.Set("tier", tier.Id)
	if err := app.Save(onBase); err == nil || !strings.Contains(err.Error(), "isn't available") {
		t.Fatalf("service accepted a base: %v", err)
	}

	runner := mustCreate(t, app, "runners", map[string]any{
		"name": "vm1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef",
	})
	parentVersion := mustCreate(t, app, "runtime_versions", map[string]any{
		"runtime": base.Id, "pool": pool.Id, "version": 2, "status": "ready", "definition_hash": "base",
		"snapshot": "templates/" + base.Id + "/v2@ready", "built_by": runner.Id,
	})
	childVersion := mustCreate(t, app, "runtime_versions", map[string]any{
		"runtime": child.Id, "pool": pool.Id, "version": 2, "status": "ready", "definition_hash": "child",
		"snapshot": "templates/" + child.Id + "/v2@ready", "built_by": runner.Id, "parent_version": parentVersion.Id,
	})
	// The create hooks already queued version 1. Retire those by making version 2 newest,
	// and the parent stays because the child version points at it.
	queued, _ := app.FindAllRecords("runtime_versions")
	for _, v := range queued {
		if v.GetInt("version") == 1 {
			v.Set("status", "ready")
			v.Set("built_by", runner.Id)
			if err := app.Save(v); err != nil {
				t.Fatal(err)
			}
		}
	}
	retireUnusedRuntimeVersions(app)
	parentLeft, err := app.FindRecordById("runtime_versions", parentVersion.Id)
	if err != nil || parentLeft.GetString("status") != "ready" {
		t.Fatalf("parent version = %v %v", parentLeft, err)
	}
	childLeft, err := app.FindRecordById("runtime_versions", childVersion.Id)
	if err != nil || childLeft.GetString("status") != "ready" {
		t.Fatalf("child version = %v %v", childLeft, err)
	}

	if err := app.Delete(base); err == nil || !strings.Contains(err.Error(), "still built on this base") {
		t.Fatalf("deleted a base with a child: %v", err)
	}
	child.Set("parent", "")
	child.Set("base_packages", []string{"FreeBSD-set-minimal-jail"})
	if err := app.Save(child); err != nil {
		t.Fatal(err)
	}
	base.Set("enabled", false)
	if err := app.Save(base); err != nil {
		t.Fatal(err)
	}
	retireUnusedRuntimeVersions(app)
	if pinned, err := app.FindRecordById("runtime_versions", parentVersion.Id); err != nil || pinned.GetString("status") != "ready" {
		t.Fatalf("disabled base dropped a version a child still clones: %v %v", pinned, err)
	}
	if err := app.Delete(base); err == nil || !strings.Contains(err.Error(), "versions before deleting") {
		t.Fatalf("deleted a runtime that still has versions: %v", err)
	}
}
