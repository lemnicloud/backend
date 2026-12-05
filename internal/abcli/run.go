package abcli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"angelcloud/backend/internal/apiformat"

	"github.com/spf13/pflag"
)

var ErrUsage = errors.New("invalid command")

const namespaceUsage = "Namespace slug or ID to act in. Needed when the API key reaches several namespaces."

const maxInput = 16 << 20

type Options struct {
	ReadOnly bool
	// Format is the output format: human, json, yaml, or toon. Empty means json.
	Format string
	// Stdin also enables local file arguments. Hosted callers leave it nil.
	Stdin io.Reader
	// MaxWait caps --wait. Hosted MCP sets it below the time a tool host allows one call.
	MaxWait time.Duration
}

type Result struct {
	Body        io.ReadCloser
	ContentType string
	// Format is the output format the command asked for; see Render.
	Format string
	// Display is how human output presents the records, from the spec's x-display.
	Display *display
}

func usage(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrUsage, fmt.Sprintf(format, args...))
}

func Run(ctx context.Context, args []string, client *Client, options Options) (Result, error) {
	catalog, err := loadCatalog()
	if err != nil {
		return Result{}, err
	}
	if len(args) != 0 && args[0] == "help" {
		args = append(slices.Clone(args[1:]), "--help")
	}
	if len(args) < 2 || isHelp(args[1]) || (len(args) == 3 && isHelp(args[2])) {
		return catalog.help(args, options)
	}
	cmd, ok := catalog.commands[strings.Join(args[:2], " ")]
	if !ok {
		return Result{}, usage("unknown command. Run abcli help to see available commands")
	}
	if options.ReadOnly && !cmd.readOnly() {
		return Result{}, usage("this tool runs only commands that change nothing. Run %s with %s", cmd.Name, MCPCommandTool)
	}

	flags := pflag.NewFlagSet(cmd.Name, pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	cmd.bindFlags(flags, options.Stdin != nil)
	if options.Format == "" {
		options.Format = FormatJSON
	}
	flags.StringVar(&options.Format, "format", options.Format, "Output format: human, json, yaml, or toon.")
	namespace := flags.String("namespace", "", namespaceUsage)
	if err := flags.Parse(args[2:]); err != nil {
		return Result{}, usage("%s", err)
	}
	client = client.WithNamespace(*namespace)
	if err := checkFormat(options.Format); err != nil {
		return Result{}, err
	}
	return cmd.run(ctx, flags.Args(), client, flags, options)
}

func (cmd command) bindFlags(flags *pflag.FlagSet, local bool) {
	for name, param := range cmd.Query {
		addFlag(flags, name, param.Schema.scalar(), param.Description)
	}
	for name, field := range cmd.BodyFields {
		// A body's namespace comes from the selected namespace; see body.
		if kind := field.scalar(); kind != "" && name != "namespace" {
			addFlag(flags, kebab(name), kind, field.Description)
		}
	}
	if cmd.JSONBody {
		description := "Send `data` as the request body, in JSON, YAML, or TOON. Body flags override fields."
		if local {
			description += " Use inline JSON, @path, or - for stdin."
		}
		flags.String("data", "", description)
	}
	if cmd.Wait {
		flags.Bool("wait", false, "Wait until the deployment succeeds or fails, then return the finished deployment.")
		flags.Int("timeout", defaultWaitSeconds, "With --wait, the most seconds to wait (1 to 900). A deployment still running then is reported as an error and keeps going.")
	}
	if len(cmd.Files) != 0 && local {
		flags.StringArray("file", nil, "Attach a multipart file as `field=path`.")
	}
}

func (cmd command) run(ctx context.Context, args []string, client *Client, flags *pflag.FlagSet, options Options) (Result, error) {
	path, err := cmd.expandPath(ctx, client, args)
	if err != nil {
		return Result{}, err
	}
	query := url.Values{}
	for flag, param := range cmd.Query {
		if flags.Changed(flag) {
			query.Set(param.Name, flags.Lookup(flag).Value.String())
		}
	}
	// Human output shows related records by name, so ask the API to expand them and keep
	// only the fields it labels them with.
	// --fields chooses the response's fields, so it replaces this.
	if options.Format == FormatHuman && cmd.Method == http.MethodGet && cmd.Display != nil && len(cmd.Display.Expand) != 0 &&
		!(flags.Lookup("fields") != nil && flags.Changed("fields")) {
		relations := slices.Sorted(maps.Keys(cmd.Display.Expand))
		fields := []string{"*"}
		for _, relation := range relations {
			fields = append(fields, "expand."+relation+"."+cmd.Display.Expand[relation])
		}
		query.Set("expand", strings.Join(relations, ","))
		query.Set("fields", strings.Join(fields, ","))
	}
	if cmd.NamespaceQuery && client.selected() {
		namespace, err := client.namespaceID(ctx)
		if err != nil {
			return Result{}, err
		}
		query.Set("namespace", namespace)
	}
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	wait, timeout, err := cmd.waitOptions(flags)
	if err != nil {
		return Result{}, err
	}
	if options.MaxWait > 0 && timeout > options.MaxWait {
		timeout = options.MaxWait
	}
	body, contentType, err := cmd.body(ctx, client, flags, options.Stdin)
	if err != nil {
		return Result{}, err
	}
	if wait {
		return cmd.runAndWait(ctx, client, path, contentType, body, options, timeout)
	}
	res, err := client.request(ctx, cmd.Method, path, contentType, accept(options.Format), body, options.ReadOnly)
	if err != nil {
		return Result{}, err
	}
	return Result{Body: res.Body, ContentType: res.Header.Get("Content-Type"), Format: options.Format, Display: cmd.Display}, nil
}

// takesService reports whether a path parameter is a service, which abcli accepts by name too.
func (cmd command) takesService(param parameter) bool {
	return param.Ref == "ServiceId" || (param.Ref == "Id" && strings.HasPrefix(cmd.Path, "/api/collections/services/records/"))
}

// readOnly reports whether the command changes nothing, so the read-only MCP tool can run it.
func (cmd command) readOnly() bool { return cmd.Level == "read" || cmd.SideEffectFree }

func (cmd command) expandPath(ctx context.Context, client *Client, args []string) (string, error) {
	var positional []string
	for _, param := range cmd.PathArgs {
		if param.Ref != "NamespaceId" {
			positional = append(positional, param.Name)
		}
	}
	if len(args) != len(positional) {
		return "", usage("expected %d positional arguments for abcli %s", len(positional), cmd.Name)
	}
	path := cmd.Path
	for _, param := range cmd.PathArgs {
		var value string
		if param.Ref == "NamespaceId" {
			var err error
			value, err = client.namespaceID(ctx)
			if err != nil {
				return "", err
			}
		} else {
			value, args = args[0], args[1:]
		}
		if value == "" || value == "." || value == ".." || strings.ContainsAny(value, "/\\") ||
			strings.ContainsFunc(value, unicode.IsControl) {
			return "", usage("%s must be a single path segment", param.Name)
		}
		if cmd.takesService(param) {
			var err error
			if value, err = client.serviceID(ctx, value); err != nil {
				return "", err
			}
		}
		path = strings.Replace(path, "{"+param.Name+"}", url.PathEscape(value), 1)
	}
	return path, nil
}

func addFlag(flags *pflag.FlagSet, name, kind, description string) {
	switch kind {
	case "boolean":
		flags.Bool(name, false, description)
	case "integer", "number":
		flags.Var(&numberFlag{kind: kind}, name, description)
	default:
		flags.String(name, "", description)
	}
}

// Preserve the JSON number as entered instead of rounding it through a float.
type numberFlag struct {
	kind  string
	value string
}

func (f *numberFlag) Type() string   { return f.kind }
func (f *numberFlag) String() string { return f.value }

func (f *numberFlag) Set(value string) error {
	if _, err := scalarJSON(f.kind, value); err != nil {
		return fmt.Errorf("expects %s", f.kind)
	}
	f.value = value
	return nil
}

func scalarJSON(kind, value string) (json.RawMessage, error) {
	switch kind {
	case "boolean":
		parsed, err := strconv.ParseBool(value)
		return json.RawMessage(strconv.FormatBool(parsed)), err
	case "number", "integer":
		raw := json.RawMessage(value)
		var number json.Number
		if len(raw) == 0 || (raw[0] != '-' && (raw[0] < '0' || raw[0] > '9')) ||
			json.Unmarshal(raw, &number) != nil || (kind == "integer" && strings.ContainsAny(value, ".eE")) {
			return nil, errors.New("invalid number")
		}
		return raw, nil
	default:
		return json.Marshal(value)
	}
}

func (cmd command) body(ctx context.Context, client *Client, flags *pflag.FlagSet, stdin io.Reader) (io.Reader, string, error) {
	if flags.Changed("file") {
		files, _ := flags.GetStringArray("file")
		return cmd.multipartBody(files)
	}
	if len(cmd.Files) != 0 && !cmd.JSONBody {
		return nil, "", usage("this operation requires a local multipart upload using --file field=path")
	}
	if !cmd.JSONBody {
		return nil, "", nil
	}
	raw := []byte("{}")
	if flags.Changed("data") {
		var err error
		data, _ := flags.GetString("data")
		raw, err = dataArgument(data, stdin)
		if err != nil {
			return nil, "", err
		}
	}
	fields := map[string]json.RawMessage{}
	object := len(bytes.TrimSpace(raw)) != 0 && bytes.TrimSpace(raw)[0] == '{'
	if object {
		if err := json.Unmarshal(raw, &fields); err != nil {
			return nil, "", usage("--data must contain valid JSON")
		}
	}
	for name, field := range cmd.BodyFields {
		flag := kebab(name)
		if field.scalar() == "" || name == "namespace" || !flags.Changed(flag) {
			continue
		}
		if !object {
			return nil, "", usage("body flags require a JSON object in --data")
		}
		value := flags.Lookup(flag).Value.String()
		encoded, err := scalarJSON(field.scalar(), value)
		if err != nil {
			return nil, "", usage("--%s expects %s", flag, field.scalar())
		}
		fields[name] = encoded
	}
	if object {
		if _, hasNamespace := cmd.BodyFields["namespace"]; hasNamespace && fields["namespace"] == nil {
			namespace, err := client.namespaceID(ctx)
			if err != nil {
				return nil, "", err
			}
			fields["namespace"], _ = json.Marshal(namespace)
		}
		if cmd.Name == "operations invoke" && emptyJSONField(fields["request_key"]) {
			key, err := newOperationRequestKey()
			if err != nil {
				return nil, "", usage("could not generate a request_key")
			}
			fields["request_key"], _ = json.Marshal(key)
		}
		raw, _ = json.Marshal(fields)
	}
	return bytes.NewReader(raw), "application/json", nil
}

func dataArgument(data string, stdin io.Reader) ([]byte, error) {
	raw := []byte(data)
	if data == "-" || strings.HasPrefix(data, "@") {
		if stdin == nil {
			return nil, usage("pass --data inline with hosted MCP")
		}
		source := stdin
		if data != "-" {
			file, err := os.Open(strings.TrimPrefix(data, "@"))
			if err != nil {
				return nil, usage("could not open the --data file")
			}
			defer file.Close()
			source = file
		}
		var err error
		raw, err = io.ReadAll(io.LimitReader(source, maxInput+1))
		if err != nil {
			return nil, usage("could not read --data")
		}
	}
	if len(raw) > maxInput {
		return nil, usage("--data must be at most 16 MiB")
	}
	if json.Valid(raw) {
		return raw, nil
	}
	// The body may also be YAML or TOON, named by the file's extension or tried in turn.
	formats := []apiformat.Format{apiformat.YAML, apiformat.TOON}
	switch strings.ToLower(filepath.Ext(data)) {
	case ".yaml", ".yml":
		formats = formats[:1]
	case ".toon":
		formats = formats[1:]
	case ".json":
		formats = nil
	}
	for _, format := range formats {
		if converted, err := apiformat.Decode(raw, format); err == nil {
			return converted, nil
		}
	}
	return nil, usage("--data must contain valid JSON, YAML, or TOON")
}

func (cmd command) multipartBody(files []string) (io.Reader, string, error) {
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	seen := map[string]bool{}
	for _, arg := range files {
		field, filename, ok := strings.Cut(arg, "=")
		if !ok || cmd.Files[field].Format != "binary" || filename == "" || seen[field] {
			return nil, "", usage("--file expects a documented file field followed by =path")
		}
		seen[field] = true
		file, err := os.Open(filename)
		if err != nil {
			return nil, "", usage("could not open the upload file")
		}
		part, err := writer.CreateFormFile(field, filepath.Base(filename))
		if err == nil {
			_, err = io.Copy(part, io.LimitReader(file, max(0, maxInput-int64(body.Len())+1)))
		}
		file.Close()
		if err != nil || body.Len() > maxInput {
			return nil, "", usage("could not read the upload or it exceeds 16 MiB")
		}
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return &body, writer.FormDataContentType(), nil
}

func isHelp(arg string) bool { return arg == "--help" || arg == "-h" }

func (catalog catalog) help(args []string, options Options) (Result, error) {
	commands := catalog.commands
	var target []string
	for _, arg := range args {
		if !isHelp(arg) {
			target = append(target, arg)
		}
	}
	var out strings.Builder
	if len(target) == 2 {
		cmd, ok := commands[strings.Join(target, " ")]
		if !ok || options.ReadOnly && !cmd.readOnly() {
			return Result{}, usage("unknown or unavailable command")
		}
		fmt.Fprintf(&out, "abcli %s", cmd.Name)
		for _, param := range cmd.PathArgs {
			if param.Ref != "NamespaceId" {
				fmt.Fprintf(&out, " <%s>", param.Name)
			}
		}
		fmt.Fprintf(&out, "\n\n%s\n%s\nAccess: %s (%s %s)\n", cmd.Summary, cmd.Description, cmd.Level, cmd.Method, cmd.Path)
		for _, flag := range slices.Sorted(maps.Keys(cmd.Query)) {
			param := cmd.Query[flag]
			fmt.Fprintf(&out, "  --%s <%s>  %s\n", flag, param.Schema.scalar(), param.Description)
		}
		if cmd.JSONBody {
			fmt.Fprintln(&out, "  --data <data>  Request body in JSON, YAML, or TOON. Body flags override individual fields.")
		}
		for _, name := range slices.Sorted(maps.Keys(cmd.BodyFields)) {
			field := cmd.BodyFields[name]
			if kind := field.scalar(); kind != "" {
				fmt.Fprintf(&out, "  --%s <%s>  %s\n", kebab(name), kind, field.Description)
			} else {
				fmt.Fprintf(&out, "  %s via --data  %s\n", name, field.Description)
			}
		}
		if options.Stdin != nil {
			for _, name := range slices.Sorted(maps.Keys(cmd.Files)) {
				fmt.Fprintf(&out, "  --file %s=path  %s\n", name, cmd.Files[name].Description)
			}
		} else if len(cmd.Files) != 0 {
			fmt.Fprintln(&out, "  Multipart uploads are available in the terminal CLI.")
		}
	} else {
		resource := ""
		if len(target) == 1 {
			resource = target[0]
		}
		fmt.Fprintln(&out, "Usage: abcli <resource> <action> [arguments] [flags]")
		fmt.Fprintln(&out, "Use abcli <resource> <action> --help for command details.")
		var previous string
		for _, name := range slices.Sorted(maps.Keys(commands)) {
			cmd := commands[name]
			group, action, _ := strings.Cut(name, " ")
			if options.ReadOnly && !cmd.readOnly() || resource != "" && resource != group {
				continue
			}
			if resource != "" {
				fmt.Fprintf(&out, "  %s %s  %s\n", group, action, cmd.Summary)
			} else if group != previous {
				fmt.Fprintf(&out, "  %s\n", group)
				previous = group
			}
			if resource != "" {
				previous = group
			}
		}
		if resource != "" && previous == "" {
			return Result{}, usage("unknown or unavailable resource")
		}
	}
	return Result{Body: io.NopCloser(strings.NewReader(out.String())), ContentType: "text/plain; charset=utf-8"}, nil
}

// newOperationRequestKey returns an idempotency key the operations invoke API accepts.
// The API requires a key matching RPCKey, which must start with a letter.
func newOperationRequestKey() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "k" + hex.EncodeToString(b[:]), nil
}

func emptyJSONField(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null" || s == `""`
}
