package skills

import (
	"strings"
	"testing"
)

func TestSkills(t *testing.T) {
	all, err := All()
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, skill := range all {
		names = append(names, skill.Name)
		if !strings.Contains(skill.Description, "Use when") {
			t.Errorf("%s: say when to use the skill in its description", skill.Name)
		}
	}
	if strings.Join(names, ",") != "github,page-publish,service-create,service-deploy,service-investigate,service-operations,service-source-edit" {
		t.Fatalf("skills %v", names)
	}
	for _, skill := range all {
		if _, ok := RuntimeNameFromSkill(skill.Name); ok {
			t.Errorf("static skill %s must not use the %s prefix", skill.Name, RuntimeSkillPrefix)
		}
	}
	if _, err := Load("service-deploy"); err != nil {
		t.Fatal(err)
	}
	if _, err := Load("missing"); err == nil {
		t.Fatal("loaded an unknown skill")
	}
}

func TestParseRejectsMalformedSkills(t *testing.T) {
	for _, raw := range []string{
		"name: x\n",
		"---\nname: x\ndescription: y\n",
		"---\nname: Bad_Name\ndescription: y\n---\nbody\n",
		"---\nname: x\n---\nbody\n",
		"---\nname: x\ndescription: y\n---\n\n",
		"---\nname x\ndescription: y\n---\nbody\n",
	} {
		if _, err := parse(raw); err == nil {
			t.Errorf("accepted %q", raw)
		}
	}
}

func TestParseRuntimeSkill(t *testing.T) {
	const body = `---
name: use-runtime-php-8
description: Follow this runtime's first-setup operations after deploy. Use when creating or operating a service on this runtime.
---

# Use this runtime

Walk post_install_operations in order.
`
	skill, err := ParseRuntimeSkill("php-8", body)
	if err != nil {
		t.Fatal(err)
	}
	if skill.Name != "use-runtime-php-8" || skill.Content != body {
		t.Fatalf("skill %+v", skill)
	}
	if got, ok := RuntimeNameFromSkill(skill.Name); !ok || got != "php-8" {
		t.Fatalf("RuntimeNameFromSkill=%q ok=%v", got, ok)
	}
	if RuntimeSkillName("php-8") != "use-runtime-php-8" {
		t.Fatal(RuntimeSkillName("php-8"))
	}
	if RuntimeSkillName("pocket-id") != "use-runtime-pocket-id" {
		t.Fatal(RuntimeSkillName("pocket-id"))
	}
	if got, ok := RuntimeNameFromSkill("use-runtime-pocket-id"); !ok || got != "pocket-id" {
		t.Fatalf("RuntimeNameFromSkill(pocket-id)=%q ok=%v", got, ok)
	}
	for _, name := range []string{"use_runtime_php_8", "using-runtime-php-8", "use_runtime_php-8"} {
		if _, ok := RuntimeNameFromSkill(name); ok {
			t.Fatalf("accepted the wrong name %q", name)
		}
		wrong := strings.Replace(body, "use-runtime-php-8", name, 1)
		if _, err := ParseRuntimeSkill("php-8", wrong); err == nil {
			t.Fatalf("accepted front matter named %q", name)
		}
	}
	if _, err := ParseRuntimeSkill("php-8", strings.Replace(body, "use-runtime-php-8", "use-runtime-other", 1)); err == nil {
		t.Fatal("accepted a skill named for a different runtime")
	}
	if _, err := ParseRuntimeSkill("php-8", "not a skill"); err == nil {
		t.Fatal("accepted malformed markdown")
	}
	if _, err := ParseRuntimeSkill("", body); err == nil {
		t.Fatal("accepted an empty runtime name")
	}
}
