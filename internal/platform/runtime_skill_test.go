package platform

import (
	"strings"
	"testing"

	"angelcloud/backend/internal/skills"
)

func testRuntimeSkillMarkdown(name, body string) string {
	return "---\nname: " + skills.RuntimeSkillName(name) + "\ndescription: Follow this runtime's first-setup operations after deploy. Use when creating or operating a service on this runtime.\n---\n\n" + body + "\n"
}

func TestRuntimeSkillValidationAndHash(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "x", "cpu_overcommit": 1, "memory_overcommit": 1})
	skill := testRuntimeSkillMarkdown("php-8", "# Use this runtime\n\nWalk post_install_operations in order.")
	rt := mustCreate(t, app, "runtimes", map[string]any{
		"name": "php-8", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id},
		"enabled": true, "skill": skill,
	})
	if modelRuntime(rt).Skill != "use-runtime-php-8" {
		t.Fatalf("catalog skill %q", modelRuntime(rt).Skill)
	}
	hash := rt.GetString("definition_hash")
	versions, err := app.CountRecords("runtime_versions")
	if err != nil || hash == "" {
		t.Fatalf("hash=%q versions=%d err=%v", hash, versions, err)
	}
	rt.Set("skill", testRuntimeSkillMarkdown("php-8", "# Use this runtime\n\nUpdated instructions."))
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	rt, _ = app.FindRecordById("runtimes", rt.Id)
	if rt.GetString("definition_hash") != hash {
		t.Fatal("changing skill must not change the template hash")
	}
	after, err := app.CountRecords("runtime_versions")
	if err != nil || after != versions {
		t.Fatalf("skill change queued a runtime build: before=%d after=%d err=%v", versions, after, err)
	}

	rt.Set("skill", "   ")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	rt, _ = app.FindRecordById("runtimes", rt.Id)
	if rt.GetString("skill") != "" || modelRuntime(rt).Skill != "" {
		t.Fatalf("whitespace skill was not cleared: %q catalog=%q", rt.GetString("skill"), modelRuntime(rt).Skill)
	}

	rt.Set("skill", "not a skill")
	if err := app.Save(rt); err == nil {
		t.Fatal("accepted malformed skill markdown")
	}
	rt.Set("skill", testRuntimeSkillMarkdown("other", "# Wrong name"))
	if err := app.Save(rt); err == nil || !strings.Contains(err.Error(), "skill") {
		t.Fatalf("accepted a skill named for a different runtime: %v", err)
	}

	base := mustCreate(t, app, "runtimes", map[string]any{
		"name": "base-x", "base": true, "freebsd_release": "15.1",
		"base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true,
	})
	base.Set("skill", testRuntimeSkillMarkdown("base-x", "# Base skill"))
	if err := app.Save(base); err == nil {
		t.Fatal("base runtime accepted a skill")
	}
}
