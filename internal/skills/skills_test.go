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
	if strings.Join(names, ",") != "service-create,service-deploy,service-investigate,service-operations,service-source-edit" {
		t.Fatalf("skills %v", names)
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
