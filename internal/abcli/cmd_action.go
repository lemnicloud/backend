package abcli

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
)

func init() {
	addNoun(noun{Name: "action", Short: "Run a service's management actions, such as first-time setup", Group: "services"})

	addCommand(&command{
		Noun: "action", Verb: "list", Short: "List a service's actions, whether each can run, and setup still due",
		Args:     []arg{serviceArg},
		Examples: []string{"action list blog"},
		Intents:  []string{"setup", "post install", "operations", "first-time setup", "admin password", "create user"},
		Run:      actionList,
	})
	addCommand(&command{
		Noun: "action", Verb: "show", Short: "Show an action's fields, current values, and availability",
		Args:     []arg{serviceArg, {Name: "action", Help: "Action key, such as site.install."}},
		Examples: []string{"action show blog site.install"},
		Run:      actionShow,
	})
	addCommand(&command{
		Noun: "action", Verb: "run", Short: "Run an action, with a flag per field, and follow it", Level: LevelWrite,
		Long: "Run a service action. Each of the action's fields is a flag named after it, such as --site-url for site_url; " +
			"abcli action show lists them, and abcli action run <service> <action> --help prints them. Values are text and " +
			"convert to the field's type; a yes/no field is a plain flag (--create-database, or --create-database=false). " +
			"A field you leave out keeps the action's current value, then its default, and a required generated password is " +
			"generated and printed once. A table action takes --table, and --row for a row action; fields from the row are " +
			"filled in. abcli follows the run until it finishes.",
		Args: []arg{serviceArg, {Name: "action", Help: "Action key, such as site.install."}},
		Flags: []flag{
			{Name: "table", Kind: kindString, Help: "Table the action belongs to, for a table action."},
			{Name: "row", Kind: kindString, Help: "Row ID, for a row action."},
			{Name: "request-key", Kind: kindString, Help: "Key to retry the same run safely. Generated when left out."},
			yesFlag, detachFlag,
		},
		Dynamic:  true,
		Examples: []string{"action run blog site.install --title Blog --username admin --email me@example.com", "action run db database.create --name app --yes"},
		Run:      actionRun,
	})
	addCommand(&command{
		Noun: "action", Verb: "runs", Short: "List a service's recent action runs",
		Args:     []arg{serviceArg},
		Examples: []string{"action runs blog"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/services/"+pathID(id)+"/operation-runs", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"id", "operation", "status", "error_code", "created"}})
		},
	})
	addCommand(&command{
		Noun: "action", Verb: "result", Short: "Show an action run, or follow it with --wait",
		Args:     []arg{serviceArg, {Name: "run", Help: "Run ID or latest. Defaults to latest.", Optional: true}},
		Flags:    []flag{waitFlag},
		Examples: []string{"action result blog", "action result blog latest --wait"},
		Run: func(x *ctx) error {
			ref := x.arg(1)
			if ref == "" {
				ref = "latest"
			}
			run, err := x.resolveRecord("action-run", ref, "service", x.arg(0))
			if err != nil {
				return err
			}
			service, id := run["service"].(string), run["id"].(string)
			if x.on("wait") {
				return x.followRun(service, id, nil)
			}
			raw, err := x.get("/api/services/"+pathID(service)+"/operation-runs/"+pathID(id), nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "action", Verb: "table", Short: "Show the rows of an action table, such as a database's users",
		Args: []arg{serviceArg, {Name: "table", Help: "Table key, from abcli action list."}},
		Flags: []flag{
			{Name: "limit", Kind: kindInt, Help: "Rows per page (up to 100)."},
			{Name: "cursor", Kind: kindString, Help: "Next page cursor from a previous result."},
			{Name: "row", Kind: kindString, Help: "Show only this row."},
		},
		Examples: []string{"action table db users"},
		Run: func(x *ctx) error {
			ops, err := x.operations(x.arg(0))
			if err != nil {
				return err
			}
			query := map[string]any{}
			x.set(query, map[string]string{"limit": "limit", "cursor": "cursor", "row": "row_key"})
			body := map[string]any{"runtime_version": ops.RuntimeVersion, "descriptor_hash": ops.DescriptorHash, "query": query}
			raw, err := x.call(http.MethodPost, "/api/services/"+pathID(ops.service)+"/operation-tables/"+url.PathEscape(x.arg(1))+"/read", nil, body)
			if err != nil {
				return err
			}
			if x.format == FormatHuman {
				var page struct {
					Rows []struct {
						ID     string
						Values map[string]any
					}
					NextCursor string `json:"next_cursor"`
				}
				if err := decode(raw, &page); err == nil {
					table := ops.Descriptor.Tables[x.arg(1)]
					var rows []map[string]any
					for _, r := range page.Rows {
						row := map[string]any{"id": r.ID}
						for k, v := range r.Values {
							row[k] = v
						}
						rows = append(rows, row)
					}
					cols := append([]string{"id"}, table.ColumnOrder...)
					out := map[string]any{"items": rows}
					if page.NextCursor != "" {
						out["next_cursor"] = page.NextCursor
					}
					return x.printValue(out, view{Columns: cols})
				}
			}
			return x.print(raw, view{})
		},
	})
}

type opField struct {
	Type            string            `json:"type"`
	Label           string            `json:"label"`
	Description     string            `json:"description,omitempty"`
	Required        bool              `json:"required,omitempty"`
	Default         any               `json:"default,omitempty"`
	PasswordCharset string            `json:"password_charset,omitempty"`
	RandomLength    int               `json:"random_length,omitempty"`
	MinLength       int               `json:"min_length,omitempty"`
	MaxLength       int               `json:"max_length,omitempty"`
	Options         map[string]string `json:"options,omitempty"`
	Runtime         string            `json:"runtime,omitempty"`
}

type operation struct {
	Type        string             `json:"type,omitempty"`
	Title       string             `json:"title"`
	Description string             `json:"description,omitempty"`
	PostInstall bool               `json:"post_install,omitempty"`
	Hidden      bool               `json:"hidden,omitempty"`
	Destructive bool               `json:"destructive,omitempty"`
	Read        bool               `json:"read,omitempty"`
	Fields      map[string]opField `json:"fields,omitempty"`
	FieldOrder  []string           `json:"field_order,omitempty"`
	Link        *struct {
		Label string `json:"label"`
		Path  string `json:"path"`
	} `json:"link,omitempty"`
}

type opTable struct {
	Title       string                     `json:"title"`
	ColumnOrder []string                   `json:"column_order"`
	Actions     map[string]json.RawMessage `json:"actions"`
	RowActions  map[string]json.RawMessage `json:"row_actions"`
}

type operationsList struct {
	Descriptor struct {
		Operations     map[string]operation `json:"operations"`
		OperationOrder []string             `json:"operation_order"`
		Tables         map[string]opTable   `json:"tables"`
		TableOrder     []string             `json:"table_order"`
	} `json:"descriptor"`
	DescriptorHash        string   `json:"descriptor_hash"`
	RuntimeVersion        string   `json:"runtime_version"`
	PostInstallOperations []string `json:"post_install_operations"`
	service               string
}

func (x *ctx) operations(serviceRef string) (*operationsList, error) {
	id, err := x.resolve("service", serviceRef)
	if err != nil {
		return nil, err
	}
	raw, err := x.get("/api/services/"+pathID(id)+"/operations", nil)
	if err != nil {
		return nil, err
	}
	var ops operationsList
	if err := decode(raw, &ops); err != nil {
		return nil, err
	}
	ops.service = id
	return &ops, nil
}

type availability struct {
	Available bool   `json:"available"`
	Reason    string `json:"reason,omitempty"`
}

func (x *ctx) inspect(service string) (status string, ops map[string]availability, tables map[string]availability) {
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(service)+"/operations/inspect", nil, map[string]any{})
	if err != nil {
		return "unknown: " + err.Error(), nil, nil
	}
	var out struct {
		Status     string
		Operations map[string]availability
		Tables     map[string]availability
	}
	_ = json.Unmarshal(raw, &out)
	return out.Status, out.Operations, out.Tables
}

func (o operationsList) order() []string {
	keys := slices.Clone(o.Descriptor.OperationOrder)
	var rest []string
	for k := range o.Descriptor.Operations {
		if !slices.Contains(keys, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

func actionList(x *ctx) error {
	ops, err := x.operations(x.arg(0))
	if err != nil {
		return err
	}
	status, avail, tableAvail := x.inspect(ops.service)
	var actions []map[string]any
	for _, key := range ops.order() {
		op := ops.Descriptor.Operations[key]
		if op.Hidden {
			continue
		}
		a := map[string]any{"action": key, "title": op.Title, "available": avail[key].Available}
		if r := avail[key].Reason; r != "" {
			a["reason"] = r
		}
		if op.PostInstall {
			a["setup"] = slices.Index(ops.PostInstallOperations, key) + 1
		}
		if op.Type == "message" {
			a["type"] = "instructions"
		}
		if op.Destructive {
			a["destructive"] = true
		}
		actions = append(actions, a)
	}
	var tables []map[string]any
	for key, t := range ops.Descriptor.Tables {
		var header, row []string
		for a := range t.Actions {
			header = append(header, a)
		}
		for a := range t.RowActions {
			row = append(row, a)
		}
		sort.Strings(header)
		sort.Strings(row)
		tables = append(tables, map[string]any{"table": key, "title": t.Title, "available": tableAvail[key].Available,
			"actions": strings.Join(header, ","), "row_actions": strings.Join(row, ",")})
	}
	sort.Slice(tables, func(i, j int) bool { return tables[i]["table"].(string) < tables[j]["table"].(string) })
	out := map[string]any{"status": status, "setup_order": ops.PostInstallOperations, "items": actions}
	if len(tables) != 0 {
		out["tables"] = tables
	}
	if x.format == FormatHuman {
		if len(ops.PostInstallOperations) != 0 {
			x.note("Setup runs in this order: %s", strings.Join(ops.PostInstallOperations, ", "))
		}
		if err := x.printValue(map[string]any{"items": actions}, view{Columns: []string{"action", "title", "available", "reason", "setup", "type"}}); err != nil {
			return err
		}
		if len(tables) != 0 {
			fmt.Fprintln(x.out)
			return x.printValue(tables, view{Columns: []string{"table", "title", "available", "actions", "row_actions"}})
		}
		return nil
	}
	return x.printValue(out, view{})
}

func actionShow(x *ctx) error {
	ops, err := x.operations(x.arg(0))
	if err != nil {
		return err
	}
	op, ok := ops.Descriptor.Operations[x.arg(1)]
	if !ok {
		return usage("%s has no action %q. abcli action list %s shows them", x.arg(0), x.arg(1), x.arg(0))
	}
	_, avail, _ := x.inspect(ops.service)
	out := map[string]any{"action": x.arg(1), "title": op.Title, "available": avail[x.arg(1)].Available}
	if r := avail[x.arg(1)].Reason; r != "" {
		out["reason"] = r
	}
	if op.Description != "" {
		out["description"] = op.Description
	}
	if op.Destructive {
		out["destructive"] = true
	}
	if op.Link != nil {
		out["link"] = op.Link
	}
	var fields []map[string]any
	for _, key := range fieldOrder(op) {
		f := op.Fields[key]
		row := map[string]any{"flag": "--" + kebab(key), "type": f.Type, "label": f.Label, "required": f.Required}
		if f.Default != nil {
			row["default"] = f.Default
		}
		if len(f.Options) != 0 {
			opts := make([]string, 0, len(f.Options))
			for k := range f.Options {
				opts = append(opts, k)
			}
			sort.Strings(opts)
			row["options"] = strings.Join(opts, ",")
		}
		if f.Description != "" {
			row["description"] = f.Description
		}
		fields = append(fields, row)
	}
	out["fields"] = fields
	if op.Read {
		if raw, err := x.call(http.MethodPost, "/api/services/"+pathID(ops.service)+"/operations/"+url.PathEscape(x.arg(1))+"/read", nil, map[string]any{}); err == nil {
			var current struct {
				Values map[string]any
			}
			if json.Unmarshal(raw, &current) == nil && len(current.Values) != 0 {
				out["current_values"] = current.Values
			}
		}
	}
	return x.printValue(out, view{Columns: []string{"flag", "type", "label", "required", "default", "options"}})
}

func fieldOrder(op operation) []string {
	keys := slices.Clone(op.FieldOrder)
	var rest []string
	for k := range op.Fields {
		if !slices.Contains(keys, k) {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	return append(keys, rest...)
}

// kebab turns a field key such as site_url into a flag name such as site-url.
func kebab(key string) string {
	return strings.NewReplacer("_", "-", ".", "-").Replace(strings.ToLower(key))
}

func actionRun(x *ctx) error {
	if err := x.parseLeadingGlobalFlags(); err != nil {
		return err
	}
	var positional []string
	for _, a := range x.args {
		if strings.HasPrefix(a, "-") {
			break
		}
		positional = append(positional, a)
	}
	help := slices.Contains(x.args, "--help") || slices.Contains(x.args, "-h")
	if len(positional) < 2 {
		if help {
			return x.printRunHelp(nil, "")
		}
		return usage("expected <service> <action>\n\nUsage: abcli action run <service> <action> [--field value ...]")
	}
	ops, err := x.operations(positional[0])
	if err != nil {
		return err
	}
	key := positional[1]
	op, ok := ops.Descriptor.Operations[key]
	if !ok {
		return usage("%s has no action %q. abcli action list %s shows them", positional[0], key, positional[0])
	}
	fieldFlags := map[string]string{}
	var extra []flag
	for _, k := range fieldOrder(op) {
		name := kebab(k)
		if slices.ContainsFunc(x.cmd.Flags, func(f flag) bool { return f.Name == name }) {
			name = "field-" + name
		}
		fieldFlags[name] = k
		f := op.Fields[k]
		kind := kindString
		if f.Type == "boolean" {
			kind = kindBool
		}
		extra = append(extra, flag{Name: name, Kind: kind, Help: fieldHelp(f)})
	}
	if help {
		return x.printRunHelp(extra, key)
	}
	x.args = joinBoolValues(x.args, extra)
	if err := x.parseDynamic(extra); err != nil {
		return err
	}
	if op.Type == "message" {
		out := map[string]any{"action": key, "instructions": op.Title}
		if op.Link != nil {
			out["link"] = op.Link
		}
		return x.printValue(out, view{Done: op.Title + ": open " + linkPath(op) + " on the service's URL. This action has nothing to run."})
	}
	values := map[string]any{}
	generated := map[string]string{}
	var serviceURL string
	bound := boundFields(ops, x.str("table"), key)
	// Fields left out keep the action's current value, when it has one, then its default.
	current := map[string]any{}
	if op.Read && x.str("table") == "" {
		if raw, err := x.call(http.MethodPost, "/api/services/"+pathID(ops.service)+"/operations/"+url.PathEscape(key)+"/read", nil, map[string]any{}); err == nil {
			var r struct{ Values map[string]any }
			if json.Unmarshal(raw, &r) == nil && r.Values != nil {
				current = r.Values
			}
		}
	}
	for name, k := range fieldFlags {
		f := op.Fields[k]
		if bound[k] {
			if x.changed(name) {
				return usage("--%s comes from the table row; leave it out", name)
			}
			continue
		}
		if x.changed(name) && f.Type == "boolean" {
			values[k] = x.on(name)
			continue
		}
		if x.changed(name) {
			value := x.str(name)
			if f.Type == "service" && !strings.Contains(value, ":") {
				endpoint, err := x.serviceEndpoint(value)
				if err != nil {
					return err
				}
				value = endpoint
			}
			values[k] = value
			continue
		}
		if v, ok := current[k]; ok && v != nil {
			values[k] = v
			continue
		}
		if f.Type == "password_random" && f.Required {
			pw, err := randomPassword(f)
			if err != nil {
				return err
			}
			values[k], generated[k] = pw, pw
			continue
		}
		if f.Default == nil {
			continue
		}
		d, isText := f.Default.(string)
		if !isText {
			values[k] = f.Default
			continue
		}
		if !strings.Contains(d, "{url}") {
			values[k] = d
			continue
		}
		if serviceURL == "" {
			raw, err := x.get("/api/collections/services/records/"+pathID(ops.service), url.Values{"fields": {"url"}})
			if err == nil {
				var s struct{ URL string }
				_ = json.Unmarshal(raw, &s)
				serviceURL = s.URL
			}
		}
		if serviceURL != "" {
			values[k] = strings.ReplaceAll(d, "{url}", serviceURL)
		}
	}
	body := map[string]any{"runtime_version": ops.RuntimeVersion, "descriptor_hash": ops.DescriptorHash, "values": values}
	requestKey := x.str("request-key")
	if requestKey == "" {
		b := make([]byte, 8)
		_, _ = rand.Read(b)
		requestKey = "abcli" + hex.EncodeToString(b)
	}
	body["request_key"] = requestKey
	if table := x.str("table"); table != "" {
		c := map[string]any{"table": table, "action": key}
		if row := x.str("row"); row != "" {
			revision, err := x.rowRevision(ops, table, row)
			if err != nil {
				return err
			}
			c["row_key"], c["row_revision"] = row, revision
		}
		body["context"] = c
	}
	if op.Destructive {
		if err := x.confirm(fmt.Sprintf("Run %s (%s) on %s? It can't be undone.", key, op.Title, positional[0])); err != nil {
			return err
		}
	}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(ops.service)+"/operations/"+url.PathEscape(key)+"/invoke", nil, body)
	if err != nil {
		return err
	}
	for k, v := range generated {
		x.note("Generated %s: %s", op.Fields[k].Label, v)
	}
	var run struct{ ID string }
	_ = json.Unmarshal(raw, &run)
	if x.on("detach") || run.ID == "" {
		return x.printRun(raw, generated)
	}
	return x.followRun(ops.service, run.ID, generated)
}

func linkPath(op operation) string {
	if op.Link == nil {
		return "/"
	}
	return op.Link.Path
}

func fieldHelp(f opField) string {
	help := f.Label
	if f.Description != "" {
		help += ". " + f.Description
	}
	var notes []string
	if f.Required {
		notes = append(notes, "required")
	}
	notes = append(notes, f.Type)
	if len(f.Options) != 0 {
		opts := make([]string, 0, len(f.Options))
		for k := range f.Options {
			opts = append(opts, k)
		}
		sort.Strings(opts)
		notes = append(notes, "one of "+strings.Join(opts, ", "))
	}
	if f.Type == "password_random" {
		notes = append(notes, "generated when left out")
	}
	if f.Type == "service" {
		notes = append(notes, "a service name or host:port")
	}
	if d, ok := f.Default.(string); ok && d != "" {
		notes = append(notes, "default "+d)
	}
	return help + " (" + strings.Join(notes, "; ") + ")"
}

func (x *ctx) printRunHelp(extra []flag, key string) error {
	var b strings.Builder
	b.WriteString(x.cmd.Long + "\n\nUsage:\n  abcli action run <service> <action> [flags]\n")
	if key != "" {
		fmt.Fprintf(&b, "\nFields of %s:\n", key)
		for _, f := range extra {
			fmt.Fprintf(&b, "  --%s string\n      %s\n", f.Name, f.Help)
		}
	}
	b.WriteString("\nFlags:\n")
	b.WriteString("  --namespace, -n  Global namespace flag; put it before the command.\n")
	b.WriteString("  --format  Output format: human, json, yaml, or toon.\n")
	for _, f := range x.cmd.Flags {
		fmt.Fprintf(&b, "  --%s  %s\n", f.Name, f.Help)
	}
	b.WriteString("\nExamples:\n" + commandExamples(x.cmd) + "\n")
	_, err := fmt.Fprint(x.out, b.String())
	return err
}

// randomPassword generates a value for a password_random field from its charset and length.
func randomPassword(f opField) (string, error) {
	charset := f.PasswordCharset
	if charset == "" {
		charset = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	}
	n := f.RandomLength
	if n <= 0 {
		n = max(f.MinLength, 24)
	}
	if f.MaxLength > 0 {
		n = min(n, f.MaxLength)
	}
	alphabet := []rune(charset)
	out := make([]rune, n)
	for i := range out {
		j, err := rand.Int(rand.Reader, big.NewInt(int64(len(alphabet))))
		if err != nil {
			return "", err
		}
		out[i] = alphabet[j.Int64()]
	}
	return string(out), nil
}

// serviceEndpoint finds the private host:port of a service by name, for a service field.
func (x *ctx) serviceEndpoint(name string) (string, error) {
	svc, err := x.resolveRecord("service", name)
	if err != nil {
		return "", err
	}
	raw, err := x.get("/api/collections/services/records/"+pathID(svc["id"].(string)), url.Values{"fields": {"network"}})
	if err != nil {
		return "", err
	}
	var s struct{ Network string }
	_ = json.Unmarshal(raw, &s)
	if s.Network == "" {
		return "", usage("%s isn't on a private network, so it has no private endpoint", name)
	}
	ns, err := x.namespace()
	if err != nil {
		return "", err
	}
	raw, err = x.get("/api/namespaces/"+pathID(ns)+"/service-options", url.Values{"network": {s.Network}, "search": {name}})
	if err != nil {
		return "", err
	}
	var page struct {
		Items []struct{ Name, Endpoint string }
	}
	_ = json.Unmarshal(raw, &page)
	for _, o := range page.Items {
		if o.Name == name && o.Endpoint != "" {
			return o.Endpoint, nil
		}
	}
	return "", fmt.Errorf("no private endpoint for %s", name)
}

func (x *ctx) rowRevision(ops *operationsList, table, row string) (string, error) {
	body := map[string]any{"runtime_version": ops.RuntimeVersion, "descriptor_hash": ops.DescriptorHash, "query": map[string]any{"row_key": row}}
	raw, err := x.call(http.MethodPost, "/api/services/"+pathID(ops.service)+"/operation-tables/"+url.PathEscape(table)+"/read", nil, body)
	if err != nil {
		return "", err
	}
	var page struct {
		Rows []struct{ ID, Revision string }
	}
	_ = json.Unmarshal(raw, &page)
	for _, r := range page.Rows {
		if r.ID == row {
			return r.Revision, nil
		}
	}
	return "", fmt.Errorf("no row %q in table %s", row, table)
}

// followRun prints a run's progress until it finishes.
func (x *ctx) followRun(service, id string, generated map[string]string) error {
	seen := 0
	final, finished, err := x.follow(
		func() ([]byte, error) {
			return x.get("/api/services/"+pathID(service)+"/operation-runs/"+pathID(id), nil)
		},
		func(raw []byte) bool {
			var r struct{ Status string }
			_ = json.Unmarshal(raw, &r)
			return r.Status == "succeeded" || r.Status == "failed" || r.Status == "unknown"
		},
		func(raw []byte) {
			var r struct {
				Events []struct{ Type, Message string }
			}
			_ = json.Unmarshal(raw, &r)
			for ; seen < len(r.Events); seen++ {
				if r.Events[seen].Type == "progress" && r.Events[seen].Message != "" {
					x.note("  %s", r.Events[seen].Message)
				}
			}
		},
	)
	if err != nil && final == nil {
		return err
	}
	if !finished {
		return x.stillRunning("run", final, "succeeded, failed, or unknown", []string{"action", "result", x.arg(0), id, "--wait"}, generated)
	}
	if err := x.printRun(final, generated); err != nil {
		return err
	}
	var r struct{ Status, ErrorCode string }
	_ = json.Unmarshal(final, &r)
	if r.Status != "succeeded" {
		return errors.New("the action " + r.Status)
	}
	return nil
}

func (x *ctx) printRun(raw []byte, generated map[string]string) error {
	if x.format == FormatHuman {
		var r struct {
			Status, Operation, ErrorCode string
			Events                       []struct {
				Type, Message string
				Success       bool
			}
		}
		if json.Unmarshal(raw, &r) == nil {
			msg := ""
			for _, e := range r.Events {
				if e.Type == "result" || e.Type == "error" {
					msg = e.Message
				}
			}
			line := fmt.Sprintf("%s %s", r.Operation, r.Status)
			if msg != "" {
				line += ": " + msg
			}
			_, err := fmt.Fprintln(x.out, line)
			return err
		}
	}
	if len(generated) == 0 {
		return x.print(raw, view{})
	}
	var r map[string]any
	if json.Unmarshal(raw, &r) != nil {
		return x.print(raw, view{})
	}
	r["generated"] = generated
	return x.printValue(r, view{})
}

// joinBoolValues turns "--flag true" into "--flag=true" for boolean flags, so both forms work.
func joinBoolValues(args []string, flags []flag) []string {
	isBool := map[string]bool{}
	for _, f := range flags {
		if f.Kind == kindBool {
			isBool["--"+f.Name] = true
		}
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		if isBool[args[i]] && i+1 < len(args) && (args[i+1] == "true" || args[i+1] == "false") {
			out = append(out, args[i]+"="+args[i+1])
			i++
			continue
		}
		out = append(out, args[i])
	}
	return out
}

// boundFields are the fields a table row action fills from the row.
func boundFields(ops *operationsList, table, action string) map[string]bool {
	out := map[string]bool{}
	t, ok := ops.Descriptor.Tables[table]
	if !ok {
		return out
	}
	for _, raw := range []json.RawMessage{t.RowActions[action], t.Actions[action]} {
		var a struct{ Bind map[string]string }
		if len(raw) != 0 && json.Unmarshal(raw, &a) == nil {
			for field := range a.Bind {
				out[field] = true
			}
		}
	}
	return out
}
