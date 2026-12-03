// Package skills holds the agent skills hosted MCP serves through load_skill. Each skill is a
// directory with a SKILL.md in the Agent Skills format: front matter with a name and a
// description, then Markdown instructions. They ship in the backend binary, so they change in
// the same commit as the API they describe.
package skills

import (
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"
	"sync"
)

//go:embed */SKILL.md
var files embed.FS

// Skill is one skill: its name, when to use it, and its full SKILL.md.
type Skill struct {
	Name        string
	Description string
	Content     string
}

var namePattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// All returns every skill, sorted by name. It fails if a skill is malformed; tests keep
// that from shipping.
var All = sync.OnceValues(func() ([]Skill, error) {
	dirs, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, err
	}
	var out []Skill
	for _, dir := range dirs {
		raw, err := fs.ReadFile(files, dir.Name()+"/SKILL.md")
		if err != nil {
			return nil, err
		}
		skill, err := parse(string(raw))
		if err != nil {
			return nil, fmt.Errorf("skill %s: %w", dir.Name(), err)
		}
		if skill.Name != dir.Name() {
			return nil, fmt.Errorf("skill %s: name %q must match its directory", dir.Name(), skill.Name)
		}
		out = append(out, skill)
	}
	slices.SortFunc(out, func(a, b Skill) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
})

// Load returns the named skill.
func Load(name string) (Skill, error) {
	all, err := All()
	if err != nil {
		return Skill{}, err
	}
	names := make([]string, 0, len(all))
	for _, skill := range all {
		if skill.Name == name {
			return skill, nil
		}
		names = append(names, skill.Name)
	}
	return Skill{}, fmt.Errorf("unknown skill %q. Available skills: %s", name, strings.Join(names, ", "))
}

// RuntimeSkillPrefix is the hosted MCP name prefix for a runtime skill from the
// runtimes collection. The skill is listed and loaded as use_runtime_<runtime name>,
// with hyphens in the runtime slug written as underscores.
const RuntimeSkillPrefix = "use_runtime_"

// A runtime name is at most 63 characters, so the MCP skill name fits in 75.
const runtimeSkillNameMax = 75

// runtimeSkillNamePattern is use_runtime_ plus the runtime slug with hyphens as underscores.
var runtimeSkillNamePattern = regexp.MustCompile(`^` + RuntimeSkillPrefix + `[a-z0-9]+(_[a-z0-9]+)*$`)

// RuntimeSkillName is the hosted MCP skill name for a runtime slug.
func RuntimeSkillName(runtimeName string) string {
	return RuntimeSkillPrefix + strings.ReplaceAll(runtimeName, "-", "_")
}

// RuntimeNameFromSkill reports the runtime slug encoded in a use_runtime_<name> skill.
func RuntimeNameFromSkill(skillName string) (string, bool) {
	name, ok := strings.CutPrefix(skillName, RuntimeSkillPrefix)
	if !ok || name == "" || strings.Contains(name, "-") {
		return "", false
	}
	slug := strings.ReplaceAll(name, "_", "-")
	if !namePattern.MatchString(slug) {
		return "", false
	}
	return slug, true
}

// ParseRuntimeSkill reads a runtime's skill field as SKILL.md. The front-matter
// name must be use_runtime_<runtimeName> with hyphens in the slug written as underscores.
func ParseRuntimeSkill(runtimeName, raw string) (Skill, error) {
	want := RuntimeSkillName(runtimeName)
	if len(want) > runtimeSkillNameMax || !namePattern.MatchString(runtimeName) {
		return Skill{}, fmt.Errorf("runtime name %q cannot be used as a skill", runtimeName)
	}
	skill, err := parseSkill(raw, runtimeSkillNameMax, runtimeSkillNamePattern)
	if err != nil {
		return Skill{}, err
	}
	if skill.Name != want {
		return Skill{}, fmt.Errorf("skill name must be %q", want)
	}
	return skill, nil
}

// parse reads the front matter: a --- block of "key: value" lines with name and description.
func parse(raw string) (Skill, error) {
	return parseSkill(raw, 64, namePattern)
}

func parseSkill(raw string, maxName int, pattern *regexp.Regexp) (Skill, error) {
	rest, ok := strings.CutPrefix(raw, "---\n")
	if !ok {
		return Skill{}, errors.New("SKILL.md must start with --- front matter")
	}
	header, body, ok := strings.Cut(rest, "\n---\n")
	if !ok {
		return Skill{}, errors.New("front matter has no closing ---")
	}
	skill := Skill{Content: raw}
	for _, line := range strings.Split(header, "\n") {
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			return Skill{}, fmt.Errorf("front matter line %q is not key: value", line)
		}
		switch strings.TrimSpace(key) {
		case "name":
			skill.Name = strings.TrimSpace(value)
		case "description":
			skill.Description = strings.TrimSpace(value)
		}
	}
	switch {
	case len(skill.Name) > maxName || !pattern.MatchString(skill.Name):
		return Skill{}, fmt.Errorf("name must be lowercase letters, digits, and single hyphens, at most %d characters", maxName)
	case skill.Description == "" || len(skill.Description) > 1024:
		return Skill{}, errors.New("description must be 1 to 1024 characters")
	case strings.TrimSpace(body) == "":
		return Skill{}, errors.New("SKILL.md has no instructions")
	}
	return skill, nil
}
