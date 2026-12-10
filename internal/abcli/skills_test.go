package abcli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"angelcloud/backend/internal/skills"
)

// CheckSkillCommands reports each abcli command a skill names, in backticks or as a JSON
// argument list, that doesn't exist or uses a flag the command lacks.
func CheckSkillCommands(content string) (problems []string, mentions int) {
	isNoun := func(word string) bool {
		word = singularNoun(word)
		return slices.ContainsFunc(nouns, func(n noun) bool { return n.Name == word })
	}
	check := func(args []string) {
		args = trimSkillGlobals(args)
		if len(args) < 2 || !isNoun(args[0]) {
			return
		}
		mentions++
		cmd := commandByName(args[0] + " " + args[1])
		if cmd == nil {
			problems = append(problems, "unknown command "+args[0]+" "+args[1])
			return
		}
		if cmd.Dynamic {
			return
		}
		for _, a := range args[2:] {
			name, isFlag := strings.CutPrefix(a, "--")
			if !isFlag || name == "" {
				continue
			}
			name, _, _ = strings.Cut(name, "=")
			if name == "namespace" || name == "format" || name == "help" {
				continue
			}
			if !slices.ContainsFunc(cmd.Flags, func(f flag) bool { return f.Name == name }) {
				problems = append(problems, "abcli "+cmd.Name()+" has no flag --"+name)
			}
		}
	}
	inline := regexp.MustCompile("`([^`\n]+)`")
	argList := regexp.MustCompile(`(?m)^\[".*\]$`)
	for _, span := range inline.FindAllStringSubmatch(content, -1) {
		fields := strings.Fields(strings.TrimPrefix(span[1], "abcli "))
		check(fields)
	}
	for _, line := range argList.FindAllString(content, -1) {
		var args []string
		if err := json.Unmarshal([]byte(line), &args); err != nil {
			problems = append(problems, "argument list that isn't a JSON string array: "+line)
			continue
		}
		check(args)
	}
	return problems, mentions
}

// trimSkillGlobals drops leading --namespace/-n and --format flags, which may
// appear before the noun in a skill's example.
func trimSkillGlobals(args []string) []string {
	for len(args) > 0 {
		switch {
		case args[0] == "--namespace" || args[0] == "-n" || args[0] == "--format":
			if len(args) < 2 {
				return nil
			}
			args = args[2:]
		case strings.HasPrefix(args[0], "--namespace=") || strings.HasPrefix(args[0], "-n=") || strings.HasPrefix(args[0], "--format="):
			args = args[1:]
		default:
			return args
		}
	}
	return args
}

// Skills name abcli commands, so a skill can't outlive a command change.
func TestSkillsNameRealCommands(t *testing.T) {
	all, err := skills.All()
	if err != nil {
		t.Fatal(err)
	}
	for _, skill := range all {
		problems, mentions := CheckSkillCommands(skill.Content)
		for _, p := range problems {
			t.Errorf("%s: %s", skill.Name, p)
		}
		if mentions == 0 {
			t.Errorf("%s names no abcli commands", skill.Name)
		}
	}
}

// Runtime skills live in the runtimes repository, beside this one in the workspace. When it's
// there, they must name real commands too.
func TestRuntimeSkillsNameRealCommands(t *testing.T) {
	files, _ := filepath.Glob("../../../runtimes/catalog/*/SKILL.md")
	if len(files) == 0 {
		t.Skip("the runtimes repository isn't beside this one")
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		problems, _ := CheckSkillCommands(string(raw))
		for _, p := range problems {
			t.Errorf("%s: %s", file, p)
		}
	}
}
