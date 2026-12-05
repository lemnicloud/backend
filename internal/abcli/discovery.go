package abcli

import (
	"encoding/json"
	"slices"
	"sort"
	"strings"
	"unicode"

	"angelcloud/backend/internal/apiformat"
)

const searchLimit = 5

type commandMatch struct {
	Command string `json:"command"`
	Summary string `json:"summary"`
	Usage   string `json:"usage"`
	Tool    string `json:"tool"`
}

type flagDoc struct {
	Flag     string `json:"flag"`
	Type     string `json:"type"`
	Help     string `json:"help"`
	Required bool   `json:"required,omitempty"`
}

type argDoc struct {
	Name     string `json:"name"`
	Help     string `json:"help,omitempty"`
	Required bool   `json:"required"`
	Repeats  bool   `json:"repeats,omitempty"`
}

type commandDetails struct {
	Command     string     `json:"command"`
	Summary     string     `json:"summary"`
	Description string     `json:"description,omitempty"`
	Usage       string     `json:"usage"`
	Tool        string     `json:"tool"`
	Access      string     `json:"access"`
	Args        []argDoc   `json:"args,omitempty"`
	Flags       []flagDoc  `json:"flags,omitempty"`
	Examples    [][]string `json:"example_args"`
	Note        string     `json:"note,omitempty"`
}

// deleteWords make delete commands eligible in search, so asking to stop something never
// suggests deleting it.
var deleteWords = []string{"delete", "remove", "destroy", "drop", "erase", "purge", "wipe", "uninstall"}

// DiscoverCommands documents abcli commands for MCP agents, in TOON. An empty query lists the
// nouns, a noun lists its commands, an exact command returns its syntax, and anything else is
// searched.
func DiscoverCommands(query string) ([]byte, error) {
	query = strings.Join(strings.Fields(strings.ToLower(query)), " ")
	query = strings.TrimPrefix(query, "abcli ")
	var result any
	switch {
	case query == "":
		type nounDoc struct {
			Noun    string   `json:"noun"`
			Summary string   `json:"summary"`
			Verbs   []string `json:"verbs"`
		}
		var out []nounDoc
		for _, n := range nouns {
			d := nounDoc{Noun: n.Name, Summary: n.Short}
			for _, c := range commands {
				if c.Noun == n.Name {
					d.Verbs = append(d.Verbs, c.Verb)
				}
			}
			out = append(out, d)
		}
		result = map[string]any{"nouns": out, "next": "Query a noun, such as service, for its commands, or an exact command, such as service deploy, for its syntax."}
	case commandByName(query) != nil:
		result = details(commandByName(query))
	case nounCommands(query) != nil:
		var matches []commandMatch
		for _, c := range nounCommands(query) {
			matches = append(matches, match(c))
		}
		result = map[string]any{"commands": matches, "next": "Query an exact command for its flags and examples."}
	default:
		result = map[string]any{"commands": search(query), "next": "Query an exact command for its flags and examples."}
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return apiformat.Encode(raw, apiformat.TOON)
}

func commandByName(name string) *command {
	nounName, verb, ok := strings.Cut(name, " ")
	if !ok {
		return findCommand("", name)
	}
	nounName = singularNoun(nounName)
	return findCommand(nounName, verb)
}

func singularNoun(name string) string {
	for _, n := range nouns {
		if pluralNoun(n.Name) == name {
			return n.Name
		}
	}
	return name
}

func nounCommands(name string) []*command {
	name = singularNoun(name)
	var out []*command
	for _, c := range commands {
		if c.Noun == name {
			out = append(out, c)
		}
	}
	return out
}

func displayName(c *command) string {
	if c.Noun == "" {
		return c.Verb
	}
	return c.Name()
}

func displayUsage(c *command) string {
	if c.Noun == "" {
		return strings.TrimPrefix(c.Usage(), " ")
	}
	return c.Usage()
}

func match(c *command) commandMatch {
	return commandMatch{Command: displayName(c), Summary: c.Short, Usage: displayUsage(c) + " [flags]", Tool: ToolForLevel(c.Level)}
}

func details(c *command) commandDetails {
	d := commandDetails{
		Command: displayName(c), Summary: c.Short, Usage: displayUsage(c) + " [flags]",
		Tool: ToolForLevel(c.Level), Access: levelName(c.Level),
	}
	if c.Long != "" && c.Long != c.Short {
		d.Description = c.Long
	}
	for _, a := range c.Args {
		d.Args = append(d.Args, argDoc{Name: a.Name, Help: a.Help, Required: !a.Optional, Repeats: a.Variadic})
	}
	for _, f := range c.Flags {
		name := "--" + f.Name
		if f.Short != "" {
			name += ", -" + f.Short
		}
		kind := f.Kind
		if kind == kindStrings {
			kind = "string, repeatable"
		}
		d.Flags = append(d.Flags, flagDoc{Flag: name, Type: kind, Help: f.Help, Required: f.Required})
	}
	for _, e := range c.Examples {
		d.Examples = append(d.Examples, splitExample(e))
	}
	switch {
	case c.Name() == "action run":
		d.Note = "Each field of the action is a flag named after it (site_url is --site-url). abcli action show <service> <action> lists the fields."
	case c.Noun == "" && c.Verb == "api":
		d.Tool = "depends on the method: GET " + MCPReadTool + ", DELETE " + MCPDeleteTool + ", others " + MCPWriteTool
	}
	return d
}

// splitExample splits an example command line into arguments, keeping quoted text together.
func splitExample(line string) []string {
	var out []string
	var cur strings.Builder
	quote := rune(0)
	inArg := false
	for _, r := range line {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote, inArg = r, true
		case quote == 0 && unicode.IsSpace(r):
			if inArg {
				out = append(out, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if inArg {
		out = append(out, cur.String())
	}
	return out
}

func terms(text string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if len(w) > 3 {
			w = strings.TrimSuffix(w, "s")
		}
		out = append(out, w)
	}
	return out
}

func search(query string) []commandMatch {
	words := terms(query)
	wantsDelete := slices.ContainsFunc(words, func(w string) bool { return slices.Contains(deleteWords, w) })
	type scored struct {
		c     *command
		score int
	}
	var results []scored
	for _, c := range commands {
		if c.Level == LevelDelete && !wantsDelete {
			continue
		}
		weights := map[string]int{}
		add := func(text string, weight int) {
			for _, t := range terms(text) {
				weights[t] = max(weights[t], weight)
			}
		}
		add(c.Long, 1)
		for _, f := range c.Flags {
			add(f.Name, 1)
		}
		add(c.Short, 2)
		add(strings.Join(c.Intents, " "), 3)
		add(c.Noun+" "+c.Verb, 4)
		score := 0
		for _, w := range words {
			score += weights[w]
		}
		for _, intent := range c.Intents {
			if strings.Contains(query, strings.ToLower(intent)) {
				score += 5
			}
		}
		if score > 0 {
			results = append(results, scored{c, score})
		}
	}
	sort.SliceStable(results, func(i, j int) bool { return results[i].score > results[j].score })
	var out []commandMatch
	for i := 0; i < len(results) && i < searchLimit; i++ {
		out = append(out, match(results[i].c))
	}
	return out
}
