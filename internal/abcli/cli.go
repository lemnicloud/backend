package abcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/internal/apiformat"

	"github.com/spf13/pflag"
	"golang.org/x/term"
)

var ErrUsage = errors.New("invalid command")

func usage(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, args...))
}

// Access levels. Each MCP run tool runs the commands of one level.
const (
	LevelRead   = "read"
	LevelWrite  = "write"
	LevelDelete = "delete"
)

// MCP tool names, one per access level.
const (
	MCPReadTool   = "run_abcli_read_command"
	MCPWriteTool  = "run_abcli_write_command"
	MCPDeleteTool = "run_abcli_delete_command"
)

// ToolForLevel is the MCP tool that runs commands of the level.
func ToolForLevel(level string) string {
	switch level {
	case LevelRead:
		return MCPReadTool
	case LevelDelete:
		return MCPDeleteTool
	default:
		return MCPWriteTool
	}
}

// noun is a command group, such as service or env.
type noun struct {
	Name, Short, Group string
}

// arg is a positional argument.
type arg struct {
	Name, Help string
	Optional   bool
	// Variadic takes the rest of the arguments; only the last argument can be.
	Variadic bool
}

// Flag kinds.
const (
	kindString  = "string"
	kindInt     = "int"
	kindBool    = "bool"
	kindStrings = "strings" // repeatable
)

type flag struct {
	Name, Short, Kind, Help, Default string
	Required                         bool
}

// command is one abcli command: abcli <noun> <verb> [args] [flags].
type command struct {
	Noun, Verb   string
	Args         []arg
	Flags        []flag
	Short, Long  string
	Level        string
	Examples     []string
	Intents      []string
	Run          func(*ctx) error
	Dynamic      bool // parses its own flags, such as action run's field flags
	Confirmation string
}

func (c *command) Name() string { return c.Noun + " " + c.Verb }

// Usage is the command line, such as "service deploy <service> [flags]".
func (c *command) Usage() string {
	parts := []string{c.Noun, c.Verb}
	for _, a := range c.Args {
		name := a.Name
		if a.Variadic {
			name += "..."
		}
		if a.Optional {
			parts = append(parts, "["+name+"]")
		} else {
			parts = append(parts, "<"+name+">")
		}
	}
	return strings.Join(parts, " ")
}

var (
	nouns    []noun
	commands []*command
)

func addNoun(n noun) { nouns = append(nouns, n) }

func addCommand(c *command) {
	if c.Level == "" {
		c.Level = LevelRead
	}
	commands = append(commands, c)
}

func findCommand(nounName, verb string) *command {
	for _, c := range commands {
		if c.Noun == nounName && c.Verb == verb {
			return c
		}
	}
	return nil
}

// Common flags.
var (
	yesFlag    = flag{Name: "yes", Short: "y", Kind: kindBool, Help: "Skip the confirmation."}
	detachFlag = flag{Name: "detach", Kind: kindBool, Help: "Return at once instead of following the work until it finishes."}
	waitFlag   = flag{Name: "wait", Kind: kindBool, Help: "Follow it until it finishes."}
)

// ctx is what a command's Run gets: its arguments, flags, API client, and output.
type ctx struct {
	context.Context
	cmd         *command
	args        []string
	flags       *pflag.FlagSet
	client      *Client
	out, errOut io.Writer
	in          io.Reader
	format      string
	// interactive is true in a terminal, where commands may prompt and show progress.
	interactive bool
	// maxWait caps how long a command follows work. Zero means no limit.
	maxWait time.Duration
	// hosted is true under MCP.
	hosted bool
	width  int
	// For commands that parse their own flags.
	rootFormat, rootNamespace *string
	env                       *rootEnv
}

// parseDynamic parses a Dynamic command's raw arguments with its flags and extra flags such
// as an action's fields. parseGlobalFlags has already taken --namespace and --format out.
func (x *ctx) parseDynamic(extra []flag) error {
	fs := pflag.NewFlagSet(x.cmd.Name(), pflag.ContinueOnError)
	fs.SetOutput(io.Discard)
	for _, f := range append(slices.Clone(x.cmd.Flags), extra...) {
		addFlag(fs, f)
	}
	fs.BoolP("help", "h", false, "")
	if err := fs.Parse(x.args); err != nil {
		return usage("%s\n\nUsage: abcli %s", err, x.cmd.Usage())
	}
	x.flags, x.args = fs, fs.Args()
	return nil
}

func (x *ctx) arg(i int) string {
	if i < len(x.args) {
		return x.args[i]
	}
	return ""
}

func (x *ctx) rest(i int) []string {
	if i < len(x.args) {
		return x.args[i:]
	}
	return nil
}

// parseGlobalFlags applies the global --namespace (-n) and --format flags
// wherever they appear before "--", and removes them from the args. Cobra does
// not parse flags for a Dynamic command, so action run receives them in its
// args, and it must know the namespace before it resolves the service.
func (x *ctx) parseGlobalFlags() error {
	var rest []string
	for i := 0; i < len(x.args); i++ {
		arg := x.args[i]
		value := func() (string, error) {
			if i+1 >= len(x.args) {
				return "", usage("%s requires a value", arg)
			}
			i++
			return x.args[i], nil
		}
		switch {
		case arg == "--":
			rest = append(rest, x.args[i:]...)
			x.args = rest
			return nil
		case arg == "--namespace" || arg == "-n":
			v, err := value()
			if err != nil {
				return err
			}
			x.selectNamespace(v)
		case strings.HasPrefix(arg, "--namespace="):
			x.selectNamespace(strings.TrimPrefix(arg, "--namespace="))
		case strings.HasPrefix(arg, "-n="):
			x.selectNamespace(strings.TrimPrefix(arg, "-n="))
		case arg == "--format":
			v, err := value()
			if err != nil {
				return err
			}
			if err := x.setFormat(v); err != nil {
				return err
			}
		case strings.HasPrefix(arg, "--format="):
			if err := x.setFormat(strings.TrimPrefix(arg, "--format=")); err != nil {
				return err
			}
		default:
			rest = append(rest, arg)
		}
	}
	x.args = rest
	return nil
}

func (x *ctx) selectNamespace(selection string) {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return
	}
	x.client = x.client.WithNamespace(selection)
	if x.rootNamespace != nil {
		*x.rootNamespace = selection
	}
}

func (x *ctx) setFormat(value string) error {
	if err := checkFormat(value); err != nil {
		return err
	}
	x.format = value
	if x.rootFormat != nil {
		*x.rootFormat = value
	}
	x.interactive = x.interactive && value == FormatHuman
	return nil
}

func (x *ctx) str(name string) string {
	v, _ := x.flags.GetString(name)
	return v
}

func (x *ctx) num(name string) int {
	v, _ := x.flags.GetInt(name)
	return v
}

func (x *ctx) on(name string) bool {
	v, _ := x.flags.GetBool(name)
	return v
}

func (x *ctx) list(name string) []string {
	v, _ := x.flags.GetStringArray(name)
	return v
}

func (x *ctx) changed(name string) bool {
	f := x.flags.Lookup(name)
	return f != nil && f.Changed
}

// set copies flags that were given into body under their API field names.
func (x *ctx) set(body map[string]any, fields map[string]string) {
	for flagName, field := range fields {
		if !x.changed(flagName) {
			continue
		}
		f := x.flags.Lookup(flagName)
		switch f.Value.Type() {
		case "bool":
			body[field] = x.on(flagName)
		case "int":
			body[field] = x.num(flagName)
		default:
			body[field] = x.str(flagName)
		}
	}
}

// namespace is the selected namespace's ID.
func (x *ctx) namespace() (string, error) { return x.client.namespaceID(x) }

// listNamespace is the namespace a list command filters by. It is empty when no
// namespace was chosen and the key reaches several, so the list spans them all.
// A chosen namespace the key does not reach is an error, never an unfiltered list.
func (x *ctx) listNamespace() (string, error) {
	ns, err := x.namespace()
	if errors.Is(err, errSeveralNamespaces) {
		return "", nil
	}
	return ns, err
}

// resolve finds a record's ID from its name or ID. parent is "service", "volume", or "".
func (x *ctx) resolve(kind, ref string, parent ...string) (string, error) {
	rec, err := x.resolveRecord(kind, ref, parent...)
	if err != nil {
		return "", err
	}
	id, _ := rec["id"].(string)
	return id, nil
}

func (x *ctx) resolveRecord(kind, ref string, parent ...string) (map[string]any, error) {
	ns, err := x.namespace()
	if err != nil {
		return nil, err
	}
	q := url.Values{"kind": {kind}, "ref": {ref}}
	if len(parent) == 2 {
		q.Set(parent[0], parent[1])
	}
	raw, err := x.call(http.MethodGet, "/api/namespaces/"+url.PathEscape(ns)+"/resolve", q, nil)
	if err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, errors.New("could not read the lookup")
	}
	return out, nil
}

// call sends one JSON request and returns the JSON response.
func (x *ctx) call(method, path string, query url.Values, body any) ([]byte, error) {
	return x.client.call(x, method, path, query, body)
}

func (x *ctx) get(path string, query url.Values) ([]byte, error) {
	return x.call(http.MethodGet, path, query, nil)
}

// decode reads a JSON response into v.
func decode(raw []byte, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return errors.New("could not read the API response")
	}
	return nil
}

// view says how human output shows a response.
type view struct {
	// Columns are a table's columns, in order. Empty shows every column that fits.
	Columns []string
	// Expand maps a relation to the field of the related record to show, such as service: name.
	Expand map[string]string
	// Done replaces an empty or uninteresting response in human output.
	Done string
}

// print writes a JSON response in the selected format.
func (x *ctx) print(raw []byte, v view) error {
	raw = bytes.TrimSpace(raw)
	switch x.format {
	case FormatJSON:
		if len(raw) == 0 {
			raw = []byte(`{}`)
		}
		var out bytes.Buffer
		if json.Indent(&out, raw, "", "  ") != nil {
			out.Reset()
			out.Write(raw)
		}
		out.WriteByte('\n')
		_, err := x.out.Write(out.Bytes())
		return err
	case FormatYAML, FormatTOON:
		if len(raw) == 0 {
			raw = []byte(`{}`)
		}
		f := apiformat.YAML
		if x.format == FormatTOON {
			f = apiformat.TOON
		}
		encoded, err := apiformat.Encode(raw, f)
		if err != nil {
			return err
		}
		if len(encoded) != 0 && encoded[len(encoded)-1] != '\n' {
			encoded = append(encoded, '\n')
		}
		_, err = x.out.Write(encoded)
		return err
	}
	if v.Done != "" {
		_, err := fmt.Fprintln(x.out, v.Done)
		return err
	}
	if len(raw) == 0 {
		_, err := fmt.Fprintln(x.out, "Done.")
		return err
	}
	value, err := apiformat.DecodeOrdered(raw)
	if err != nil {
		_, err = x.out.Write(append(raw, '\n'))
		return err
	}
	width := x.width
	if width <= 0 {
		width = 120
	}
	h := human{w: x.out, width: width, display: &display{Columns: v.Columns, Expand: v.Expand}}
	h.document(value)
	return h.err
}

// printValue marshals a Go value and prints it.
func (x *ctx) printValue(value any, v view) error {
	raw, err := json.Marshal(value)
	if err != nil {
		return err
	}
	return x.print(raw, v)
}

// note writes a line of progress or advice to stderr in a terminal. Machine output stays clean.
func (x *ctx) note(format string, args ...any) {
	if x.format == FormatHuman && !x.hosted {
		fmt.Fprintf(x.errOut, format+"\n", args...)
	}
}

// confirm asks before something that can't be undone. --yes skips it. Without a terminal the
// command needs --yes.
func (x *ctx) confirm(question string) error {
	if x.flags.Lookup("yes") != nil && x.on("yes") {
		return nil
	}
	if !x.interactive {
		return usage("%s Add --yes to confirm.", question)
	}
	fmt.Fprintf(x.errOut, "%s [y/N] ", question)
	answer, _ := readLine(x.in)
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return nil
	}
	return errors.New("cancelled")
}

// ask prompts for a value in a terminal, or fails naming the flag.
func (x *ctx) ask(flagName, prompt string) (string, error) {
	if v := x.str(flagName); v != "" {
		return v, nil
	}
	if !x.interactive {
		return "", usage("--%s is required. Run abcli %s --help for an example.", flagName, x.cmd.Name())
	}
	fmt.Fprintf(x.errOut, "%s: ", prompt)
	answer, err := readLine(x.in)
	answer = strings.TrimSpace(answer)
	if err != nil || answer == "" {
		return "", usage("--%s is required", flagName)
	}
	return answer, nil
}

func readLine(r io.Reader) (string, error) {
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		if n == 1 {
			if buf[0] == '\n' {
				return b.String(), nil
			}
			b.WriteByte(buf[0])
		}
		if err != nil {
			return b.String(), err
		}
	}
}

// keyValues splits KEY=VALUE arguments at the first =.
func keyValues(items []string) ([][2]string, error) {
	out := make([][2]string, 0, len(items))
	for _, item := range items {
		key, value, ok := strings.Cut(item, "=")
		if !ok || key == "" {
			return nil, usage("%q must be KEY=VALUE", item)
		}
		out = append(out, [2]string{key, value})
	}
	return out, nil
}

// follow polls fetch until done reports the work finished, calling report with each state.
// Under MCP it stops at maxWait and returns the last state with finished false, so the agent
// can call again. In a terminal it runs until the work finishes or the user interrupts.
func (x *ctx) follow(fetch func() ([]byte, error), done func([]byte) bool, report func([]byte)) ([]byte, bool, error) {
	var deadline time.Time
	if x.maxWait > 0 {
		deadline = time.Now().Add(x.maxWait)
	}
	for {
		raw, err := fetch()
		if err != nil {
			return nil, false, err
		}
		if report != nil {
			report(raw)
		}
		if done(raw) {
			return raw, true, nil
		}
		wait := pollInterval
		if !deadline.IsZero() {
			left := time.Until(deadline)
			if left <= 0 {
				return raw, false, nil
			}
			wait = min(wait, left)
		}
		select {
		case <-x.Done():
			return raw, false, x.Err()
		case <-time.After(wait):
		}
	}
}

// stillRunning prints work that outlived maxWait: that it isn't finished, why that's fine, and the
// exact arguments that keep following it. kind names the record, such as deployment or run;
// generated holds passwords abcli made for the request, which can't be shown later.
func (x *ctx) stillRunning(kind string, record []byte, ends string, next []string, generated map[string]string) error {
	var r struct{ Status string }
	_ = json.Unmarshal(record, &r)
	x.note("Still %s. Follow it with abcli %s", r.Status, strings.Join(next, " "))
	var out bytes.Buffer
	field := func(key string, value any) {
		raw, _ := json.Marshal(value)
		if out.Len() == 0 {
			out.WriteByte('{')
		} else {
			out.WriteByte(',')
		}
		k, _ := json.Marshal(key)
		out.Write(k)
		out.WriteByte(':')
		out.Write(raw)
	}
	field("finished", false)
	field("status", r.Status)
	field("message", fmt.Sprintf("Still %s after %d seconds, and it keeps going on its own. Run next to keep waiting, "+
		"again each time it returns, until the status is %s.", r.Status, int(x.maxWait.Seconds()), ends))
	field("next", next)
	if len(generated) != 0 {
		field("generated", generated)
	}
	field(kind, json.RawMessage(record))
	out.WriteByte('}')
	return x.print(out.Bytes(), view{})
}

// pollInterval is how often follow reads the work. Tests shorten it.
var pollInterval = 2 * time.Second

// isTerminal reports whether both stdin and stderr are terminals.
func isTerminal() bool {
	return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stderr.Fd()))
}

// pathID escapes a record ID for a URL path.
func pathID(id string) string { return url.PathEscape(id) }

func itoa(n int) string { return strconv.Itoa(n) }

// sortedNouns lists the nouns in their display order.
func sortedNouns() []noun {
	out := slices.Clone(nouns)
	return out
}
