package abcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"unicode"

	"angelcloud/backend/internal/apiformat"

	"github.com/spf13/pflag"
)

const (
	MCPCommandTool     = "run_abcli_command"
	MCPReadCommandTool = "run_abcli_ro_command"
	searchLimit        = 5
)

type commandMatch struct {
	Command      string   `json:"command"`
	Summary      string   `json:"summary"`
	Access       string   `json:"access"`
	Tool         string   `json:"tool,omitempty"`
	TerminalOnly bool     `json:"terminal_only,omitempty"`
	StartArgs    []string `json:"start_args,omitempty"`
	// Fields are the body fields the query matched, such as desired_state for "stop a
	// service". Set them with the command's flags or --data.
	Fields []string `json:"fields,omitempty"`
}

type searchEntry struct {
	match commandMatch
	terms map[string]int
	// resource and action hold the search terms of the command's two name parts, such as
	// [service] and [list] for "services list".
	resource, action []string
	intents          [][]string
	startArgs        []string
	// fields maps each body field to its search terms: its name's words and its allowed
	// values, such as desired_state to [desired state running stopped].
	fields      map[string][]string
	destructive bool
}

// fieldWeight ranks a term found only in a body field below the same term in the command's
// name, summary, or description, which weigh 2, 4, and 6.
const fieldWeight = 1

// queryVocabulary adds the API's words for things people say differently. Changing a field
// of something that exists is an update.
var queryVocabulary = map[string][]string{
	"start": {"running", "update"}, "resume": {"running", "update"}, "unpause": {"running", "update"},
	"stop": {"stopped", "update"}, "pause": {"stopped", "update"}, "halt": {"stopped", "update"}, "suspend": {"stopped", "update"},
	"scale": {"cell", "count", "update"}, "replica": {"cell", "count", "update"}, "instance": {"cell", "count", "update"},
	"resize": {"tier", "update"}, "size": {"tier", "update"}, "plan": {"tier", "update"},
}

// deleteWords are the words that let a Delete-level command appear in search results, so a
// query like "stop a service" never suggests deleting one.
var deleteWords = []string{"delete", "remove", "destroy", "drop", "erase", "purge", "wipe", "uninstall", "deprovision"}

type discoveryIndex struct {
	catalog
	resources map[string][]commandMatch
	entries   []searchEntry
}

var loadDiscovery = sync.OnceValues(func() (discoveryIndex, error) {
	catalog, err := loadCatalog()
	if err != nil {
		return discoveryIndex{}, err
	}
	index := discoveryIndex{catalog: catalog, resources: map[string][]commandMatch{}}
	for _, name := range slices.Sorted(maps.Keys(catalog.commands)) {
		cmd := catalog.commands[name]
		resource, _, _ := strings.Cut(name, " ")
		match := cmd.discoveryMatch()
		index.resources[resource] = append(index.resources[resource], match)
		weights := map[string]int{}
		fields := map[string][]string{}
		for field, definition := range cmd.BodyFields {
			terms := searchTerms(strings.ReplaceAll(field, "_", " "))
			for _, value := range definition.Enum {
				if text, ok := value.(string); ok {
					terms = append(terms, searchTerms(text)...)
				}
			}
			fields[field] = terms
			for _, term := range terms {
				weights[term] = fieldWeight
			}
		}
		for i, text := range []string{cmd.Description, cmd.Summary, name} {
			for _, term := range searchTerms(text) {
				weights[term] = 2 * (i + 1)
			}
		}
		resourceName, action, _ := strings.Cut(name, " ")
		var intents [][]string
		for _, hint := range cmd.Intents {
			if ts := searchTerms(hint); len(ts) > 0 {
				intents = append(intents, ts)
			}
		}
		var startArgs []string
		if cmd.readOnly() && len(intents) > 0 {
			startArgs = strings.Fields(name)
			for _, param := range cmd.PathArgs {
				if param.Ref != "NamespaceId" {
					startArgs = append(startArgs, "<"+param.Name+">")
				}
			}
		}
		index.entries = append(index.entries, searchEntry{match: match, terms: weights,
			resource: searchTerms(resourceName), action: searchTerms(action), fields: fields, destructive: cmd.Level == "delete", intents: intents, startArgs: startArgs})
	}
	return index, nil
})

// DiscoverCommands returns TOON documentation from the CLI catalog without running a command.
func DiscoverCommands(query string) ([]byte, error) {
	index, err := loadDiscovery()
	if err != nil {
		return nil, err
	}
	result, err := index.lookup(strings.Join(strings.Fields(strings.ToLower(query)), " "))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return apiformat.Encode(raw, apiformat.TOON)
}

func (index discoveryIndex) lookup(query string) (any, error) {
	if query == "" {
		resources := slices.Sorted(maps.Keys(index.resources))
		return struct {
			Resources []string `json:"resources"`
			Next      string   `json:"next"`
		}{resources, "Use a resource name as query to list its commands."}, nil
	}
	if cmd, ok := index.commands[query]; ok {
		return index.details(cmd)
	}
	if commands := index.resources[query]; len(commands) != 0 {
		return commandMatches{commands, "Use an exact command name as query for syntax and examples."}, nil
	}
	return index.search(query), nil
}

type commandMatches struct {
	Commands []commandMatch `json:"commands"`
	Next     string         `json:"next"`
}

func (index discoveryIndex) search(query string) commandMatches {
	terms := map[string]bool{}
	destructive := false
	for _, term := range searchTerms(query) {
		terms[term] = true
		destructive = destructive || slices.Contains(deleteWords, term)
	}
	// Words the user said keep priority: vocabulary only adds terms.
	said := maps.Clone(terms)
	for term := range said {
		for _, extra := range queryVocabulary[term] {
			terms[extra] = true
		}
	}
	type rankedMatch struct {
		match               commandMatch
		resource            string
		named, pair, intent bool
		matched, weight     int
	}
	all := func(words []string) bool {
		return len(words) != 0 && !slices.ContainsFunc(words, func(word string) bool { return !terms[word] })
	}
	var ranked []rankedMatch
	for _, entry := range index.entries {
		if entry.destructive && !destructive {
			continue
		}
		resource, _, _ := strings.Cut(entry.match.Command, " ")
		match := rankedMatch{match: entry.match, resource: resource, named: all(entry.resource)}
		for _, field := range slices.Sorted(maps.Keys(entry.fields)) {
			if slices.ContainsFunc(entry.fields[field], func(term string) bool { return terms[term] }) {
				match.match.Fields = append(match.match.Fields, field)
			}
		}
		// A query that names both a command's resource and its action, such as "list
		// services", asks for that command, however many other words it has.
		match.pair = match.named && all(entry.action)
		// Exact resource/action requests still win. Otherwise explicit intent hints
		// favor the command designed for this task over generic words like "check".
		match.intent = slices.ContainsFunc(entry.intents, func(hint []string) bool {
			return !slices.ContainsFunc(hint, func(term string) bool { return !said[term] })
		})
		for term, weight := range entry.terms {
			if terms[term] {
				match.matched++
				match.weight += weight
			}
		}
		if match.intent {
			match.match.StartArgs = entry.startArgs
		}
		if match.matched != 0 || match.intent {
			ranked = append(ranked, match)
		}
	}
	// Entries start in command-name order, so ties have a stable order.
	slices.SortStableFunc(ranked, func(a, b rankedMatch) int {
		switch {
		case a.pair != b.pair:
			if a.pair {
				return -1
			}
			return 1
		case a.intent != b.intent:
			if a.intent {
				return -1
			}
			return 1
		case a.matched != b.matched:
			return b.matched - a.matched
		}
		return b.weight - a.weight
	})
	// A query may ask about several resources. Keep the best command of each resource it
	// names, then fill the remaining places in rank order.
	chosen := make([]bool, len(ranked))
	count, seen := 0, map[string]bool{}
	for i, match := range ranked {
		if count < searchLimit && match.named && !seen[match.resource] {
			chosen[i], seen[match.resource] = true, true
			count++
		}
	}
	for i := range ranked {
		if count < searchLimit && !chosen[i] {
			chosen[i] = true
			count++
		}
	}
	commands := make([]commandMatch, 0, count)
	for i, match := range ranked {
		if chosen[i] {
			commands = append(commands, match.match)
		}
	}
	if len(commands) == 0 {
		return commandMatches{commands, "No matching commands. Use an empty query to browse resources."}
	}
	if len(commands[0].StartArgs) != 0 {
		return commandMatches{commands, "Use start_args with the listed read tool after replacing placeholders. Look up the exact command only if you need optional flags."}
	}
	return commandMatches{commands, "Use an exact command name as query for syntax and examples."}
}

func searchTerms(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	terms := words[:0]
	for _, word := range words {
		switch word {
		case "a", "an", "the", "i", "to", "in", "on", "for", "of", "with", "my", "me", "how", "can", "do", "show", "command", "commands":
			continue
		}
		if len(word) > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") && !strings.HasSuffix(word, "us") {
			word = strings.TrimSuffix(word, "s")
		}
		terms = append(terms, word)
	}
	return terms
}

func (cmd command) discoveryMatch() commandMatch {
	match := commandMatch{Command: cmd.Name, Summary: cmd.Summary, Access: cmd.Level, Tool: MCPCommandTool}
	if len(cmd.Files) != 0 && !cmd.JSONBody {
		match.Tool = ""
		match.TerminalOnly = true
	} else if cmd.readOnly() {
		match.Tool = MCPReadCommandTool
	}
	return match
}

type commandArgument struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description,omitempty"`
}

type commandDetails struct {
	commandMatch
	Description string            `json:"description,omitempty"`
	Method      string            `json:"method"`
	Syntax      string            `json:"syntax"`
	Arguments   []commandArgument `json:"arguments,omitempty"`
	Flags       []commandArgument `json:"flags"`
	Body        *requestSchema    `json:"request_body,omitempty"`
	ExampleArgs []string          `json:"example_args"`
	Note        string            `json:"note,omitempty"`
}

type requestSchema struct {
	ContentType string `json:"content_type"`
	Required    bool   `json:"required"`
	Schema      any    `json:"schema"`
}

func (index discoveryIndex) details(cmd command) (commandDetails, error) {
	match := cmd.discoveryMatch()
	detail := commandDetails{
		commandMatch: match, Description: cmd.Description, Method: cmd.Method,
		Syntax: "abcli " + cmd.Name, ExampleArgs: strings.Fields(cmd.Name),
	}
	for _, param := range cmd.PathArgs {
		if param.Ref == "NamespaceId" {
			detail.Note = "The namespace is --namespace, or the API key's when it reaches only one."
			continue
		}
		detail.Arguments = append(detail.Arguments, commandArgument{param.Name, param.Schema.scalar(), param.Description})
		placeholder := "<" + param.Name + ">"
		detail.Syntax += " " + placeholder
		detail.ExampleArgs = append(detail.ExampleArgs, placeholder)
	}
	flags := pflag.NewFlagSet(cmd.Name, pflag.ContinueOnError)
	cmd.bindFlags(flags, match.TerminalOnly)
	flags.String("format", FormatTOON, "Output format: "+strings.Join(outputFormats, ", ")+".")
	flags.String("namespace", "", namespaceUsage)
	flags.VisitAll(func(flag *pflag.Flag) {
		detail.Flags = append(detail.Flags, commandArgument{"--" + flag.Name, flag.Value.Type(), flag.Usage})
	})
	detail.Syntax += " [flags]"
	contentType := "application/json"
	if match.TerminalOnly {
		contentType = "multipart/form-data"
	}
	if body, ok := cmd.RequestBody.Content[contentType]; ok {
		schema, err := index.bundleSchema(body.Schema)
		if err != nil {
			return commandDetails{}, fmt.Errorf("%s request schema: %w", cmd.Name, err)
		}
		detail.Body = &requestSchema{contentType, cmd.RequestBody.Required, schema}
		if _, ok := cmd.BodyFields["namespace"]; ok {
			detail.Note = "When --data omits namespace, the CLI uses --namespace, or the API key's namespace when it reaches only one."
		}
		switch {
		case match.TerminalOnly:
			for _, name := range slices.Sorted(maps.Keys(cmd.Files)) {
				if cmd.Files[name].Format == "binary" {
					detail.ExampleArgs = append(detail.ExampleArgs, "--file", name+"=<path>")
					break
				}
			}
		case len(body.Example) != 0:
			var example bytes.Buffer
			if err := json.Compact(&example, body.Example); err != nil {
				return commandDetails{}, err
			}
			detail.ExampleArgs = append(detail.ExampleArgs, "--data", example.String())
		case cmd.RequestBody.Required:
			detail.ExampleArgs = append(detail.ExampleArgs, "--data", "<json>")
		}
	}
	return detail, nil
}

// bundleSchema makes OpenAPI component references usable without fetching the full spec.
func (index discoveryIndex) bundleSchema(raw json.RawMessage) (any, error) {
	var root map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&root); err != nil {
		return nil, err
	}
	definitions := map[string]any{}
	if err := index.bundleRefs(root, definitions); err != nil {
		return nil, err
	}
	if len(definitions) != 0 {
		root["$defs"] = definitions
	}
	return root, nil
}

func (index discoveryIndex) bundleRefs(value any, definitions map[string]any) error {
	switch value := value.(type) {
	case map[string]any:
		if ref, ok := value["$ref"].(string); ok {
			if name, local := strings.CutPrefix(ref, "#/components/schemas/"); local {
				value["$ref"] = "#/$defs/" + name
				if _, exists := definitions[name]; !exists {
					var schema any
					decoder := json.NewDecoder(bytes.NewReader(index.schemas[name]))
					decoder.UseNumber()
					if err := decoder.Decode(&schema); err != nil {
						return fmt.Errorf("component %s: %w", name, err)
					}
					definitions[name] = schema
					if err := index.bundleRefs(schema, definitions); err != nil {
						return err
					}
				}
			}
		}
		for _, item := range value {
			if err := index.bundleRefs(item, definitions); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range value {
			if err := index.bundleRefs(item, definitions); err != nil {
				return err
			}
		}
	}
	return nil
}
