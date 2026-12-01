package abcli

import (
	"encoding/json"
	"io"
	"regexp"
	"strings"
	"testing"

	"angelcloud/backend/internal/skills"

	"github.com/spf13/pflag"
)

// Skills name abcli commands in backticks and as JSON argument lists. Each must be a real
// command, with flags it accepts, so a skill can't outlive an API change.
func TestSkillsNameRealCommands(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	all, err := skills.All()
	if err != nil {
		t.Fatal(err)
	}
	resources := map[string]bool{}
	for name := range catalog.commands {
		resource, _, _ := strings.Cut(name, " ")
		resources[resource] = true
	}
	check := func(skill string, args []string) {
		t.Helper()
		if len(args) < 2 || !resources[args[0]] {
			return
		}
		cmd, ok := catalog.commands[args[0]+" "+args[1]]
		if !ok {
			t.Errorf("%s names unknown command %q", skill, args[0]+" "+args[1])
			return
		}
		flags := pflag.NewFlagSet(cmd.Name, pflag.ContinueOnError)
		flags.SetOutput(io.Discard)
		cmd.bindFlags(flags, true)
		flags.String("format", "", "")
		flags.String("namespace", "", "")
		for _, arg := range args[2:] {
			name, isFlag := strings.CutPrefix(arg, "--")
			name, _, _ = strings.Cut(name, "=")
			if isFlag && flags.Lookup(name) == nil {
				t.Errorf("%s uses %s with unknown flag --%s", skill, cmd.Name, name)
			}
		}
	}
	inline := regexp.MustCompile("`([^`\n]+)`")
	argList := regexp.MustCompile(`(?m)^\[".*\]$`)
	for _, skill := range all {
		mentions := 0
		for _, span := range inline.FindAllStringSubmatch(skill.Content, -1) {
			if fields := strings.Fields(span[1]); len(fields) >= 2 && resources[fields[0]] {
				mentions++
				check(skill.Name, fields)
			}
		}
		for _, line := range argList.FindAllString(skill.Content, -1) {
			var args []string
			if err := json.Unmarshal([]byte(line), &args); err != nil {
				t.Errorf("%s has an argument list that isn't a JSON string array: %s", skill.Name, line)
				continue
			}
			mentions++
			check(skill.Name, args)
		}
		if mentions == 0 {
			t.Errorf("%s names no abcli commands", skill.Name)
		}
	}
}
