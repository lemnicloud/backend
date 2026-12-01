package abcli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"angelcloud/backend/internal/apiformat"

	"golang.org/x/term"
)

// Output formats. human is drawn by the CLI from JSON; the others come from the API,
// which picks them with the Accept header.
const (
	FormatHuman = "human"
	FormatJSON  = "json"
	FormatYAML  = "yaml"
	FormatTOON  = "toon"
)

// FormatEnv names the environment variable that sets the CLI's default output format.
const FormatEnv = "ANGELBASE_CLI_FORMAT"

var outputFormats = []string{FormatHuman, FormatJSON, FormatYAML, FormatTOON}

func checkFormat(format string) error {
	if !slices.Contains(outputFormats, format) {
		return usage("--format must be one of %s", strings.Join(outputFormats, ", "))
	}
	return nil
}

// accept is the Accept header that asks the API for a format. human renders JSON.
func accept(format string) string {
	switch format {
	case FormatYAML:
		return apiformat.YAML.MediaType()
	case FormatTOON:
		return apiformat.TOON.MediaType()
	default:
		return apiformat.JSON.MediaType()
	}
}

// Render writes a command's result in the format. width is the terminal width for human
// tables; 0 uses a default.
func Render(w io.Writer, result Result, format string, width int) error {
	defer result.Body.Close()
	isJSON := false
	if f, ok := apiformat.FromMediaType(result.ContentType); ok && f == apiformat.JSON {
		isJSON = true
	}
	if !isJSON || (format != FormatHuman && format != FormatJSON) {
		_, err := io.Copy(w, result.Body)
		return err
	}
	raw, err := io.ReadAll(io.LimitReader(result.Body, maxInput+1))
	if err != nil {
		return err
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		if format == FormatHuman {
			_, err = fmt.Fprintln(w, "Done.")
		}
		return err
	}
	if format == FormatJSON {
		var out bytes.Buffer
		if json.Indent(&out, raw, "", "  ") != nil {
			_, err = w.Write(raw)
			return err
		}
		out.WriteByte('\n')
		_, err = w.Write(out.Bytes())
		return err
	}
	value, err := apiformat.DecodeOrdered(raw)
	if err != nil {
		_, err = w.Write(raw)
		return err
	}
	if width <= 0 {
		width = 120
	}
	h := human{w: w, width: width, display: result.Display}
	h.document(value)
	return h.err
}

// terminalWidth is the width of the terminal on stdout, or 0 when it isn't one.
func terminalWidth() int {
	if columns, err := strconv.Atoi(os.Getenv("COLUMNS")); err == nil && columns > 0 {
		return columns
	}
	if width, _, err := term.GetSize(int(os.Stdout.Fd())); err == nil {
		return width
	}
	return 0
}

// Fields PocketBase adds to every record, which say nothing to a reader.
var hiddenFields = []string{"collectionId", "collectionName"}

const maxCell = 40

type human struct {
	w       io.Writer
	width   int
	display *display
	err     error
}

func (h *human) printf(format string, args ...any) {
	if h.err == nil {
		_, h.err = fmt.Fprintf(h.w, format, args...)
	}
}

func (h *human) document(value any) {
	switch value := value.(type) {
	case apiformat.Object:
		if items, ok := value.Get("items"); ok {
			if list, ok := items.([]any); ok {
				h.list(h.resolveAll(list), "", true)
				h.pageFooter(value)
				return
			}
		}
		if len(value) == 1 {
			if text, ok := value[0].Value.(string); ok && strings.Contains(text, "\n") {
				h.printf("%s", strings.TrimRight(text, "\n")+"\n")
				return
			}
		}
		h.object(h.resolve(value), "", true)
	case []any:
		h.list(h.resolveAll(value), "", true)
	default:
		h.printf("%s\n", scalar(value))
	}
}

func (h *human) pageFooter(page apiformat.Object) {
	number := func(key string) (int64, bool) {
		v, ok := page.Get(key)
		n, isNumber := v.(json.Number)
		if !ok || !isNumber {
			return 0, false
		}
		i, err := n.Int64()
		return i, err == nil
	}
	if cursor, ok := page.Get("next_cursor"); ok {
		if next, _ := cursor.(string); next != "" {
			h.printf("\nMore results: --cursor %s\n", next)
		}
		return
	}
	current, ok := number("page")
	if !ok {
		return
	}
	pages, hasPages := number("totalPages")
	total, hasTotal := number("totalItems")
	if hasPages && pages >= 0 && hasTotal && total >= 0 {
		h.printf("\nPage %d of %d, %d %s\n", current, max(pages, 1), total, plural(total, "item", "items"))
	} else {
		h.printf("\nPage %d\n", current)
	}
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func (h *human) resolveAll(items []any) []any {
	out := make([]any, len(items))
	for i, item := range items {
		if object, ok := item.(apiformat.Object); ok {
			item = h.resolve(object)
		}
		out[i] = item
	}
	return out
}

// resolve replaces each declared relation with the labels of its expanded records, and
// drops PocketBase's expand block. A relation the API didn't expand, because the caller
// can't read the related record, shows as "-" rather than an ID.
func (h *human) resolve(record apiformat.Object) apiformat.Object {
	expanded, _ := record.Get("expand")
	related, _ := expanded.(apiformat.Object)
	out := make(apiformat.Object, 0, len(record))
	for _, m := range record {
		if m.Key == "expand" {
			continue
		}
		if label, ok := h.relation(m.Key); ok && !blank(m.Value) {
			value, _ := related.Get(m.Key)
			m.Value = labels(value, label)
		}
		out = append(out, m)
	}
	return out
}

func (h *human) relation(field string) (string, bool) {
	if h.display == nil {
		return "", false
	}
	label, ok := h.display.Expand[field]
	return label, ok
}

func labels(value any, label string) any {
	switch value := value.(type) {
	case apiformat.Object:
		if name, ok := value.Get(label); ok && !blank(name) {
			return name
		}
	case []any:
		names := []any{}
		for _, item := range value {
			if name := labels(item, label); name != nil {
				names = append(names, name)
			}
		}
		if len(names) != 0 {
			return names
		}
	}
	return nil
}

func blank(value any) bool {
	switch value := value.(type) {
	case nil:
		return true
	case string:
		return value == ""
	case []any:
		return len(value) == 0
	}
	return false
}

// list prints an array: a table when its items are objects, otherwise one item per line.
// A top-level list uses the command's declared columns.
func (h *human) list(items []any, indent string, top bool) {
	if len(items) == 0 {
		h.printf("%sNo results.\n", indent)
		return
	}
	rows := make([]apiformat.Object, 0, len(items))
	for _, item := range items {
		object, ok := item.(apiformat.Object)
		if !ok {
			for _, item := range items {
				h.printf("%s%s\n", indent, scalar(item))
			}
			return
		}
		rows = append(rows, object)
	}
	h.table(rows, indent, top)
}

func (h *human) table(rows []apiformat.Object, indent string, top bool) {
	// A column appears only if every row's value fits in a cell.
	var columns, nested []string
	for _, row := range rows {
		for _, m := range row {
			if !cellable(m.Value) && !slices.Contains(nested, m.Key) {
				nested = append(nested, m.Key)
			}
			if !slices.Contains(columns, m.Key) && !slices.Contains(hiddenFields, m.Key) {
				columns = append(columns, m.Key)
			}
		}
	}
	columns = slices.DeleteFunc(columns, func(c string) bool { return slices.Contains(nested, c) })
	rank := columnRank
	if declared := h.columns(top); declared != nil {
		// The spec names the columns and their order; anything else stays out of the table.
		columns = slices.DeleteFunc(columns, func(c string) bool { return !slices.Contains(declared, c) })
		rank = func(c string) int { return slices.Index(declared, c) }
	}
	cells := make([][]string, len(rows))
	widths := make([]int, len(columns))
	for i, column := range columns {
		widths[i] = utf8.RuneCountInString(header(column))
	}
	for r, row := range rows {
		cells[r] = make([]string, len(columns))
		for i, column := range columns {
			value, _ := row.Get(column)
			cell := truncate(scalar(value), maxCell)
			cells[r][i] = cell
			widths[i] = max(widths[i], utf8.RuneCountInString(cell))
		}
	}
	// Fill the terminal width with the columns that say most about a row, and show them in
	// that order: identity, then state, then the rest in the API's order. A wide table
	// drops its least useful columns.
	order := make([]int, len(columns))
	for i := range order {
		order[i] = i
	}
	slices.SortStableFunc(order, func(a, b int) int { return rank(columns[a]) - rank(columns[b]) })
	shown, used := []int{}, utf8.RuneCountInString(indent)
	for _, i := range order {
		need := widths[i]
		if len(shown) > 0 {
			need += 2
		}
		if len(shown) > 0 && used+need > h.width {
			continue
		}
		shown, used = append(shown, i), used+need
	}
	slices.SortStableFunc(shown, func(a, b int) int {
		if order := rank(columns[a]) - rank(columns[b]); order != 0 {
			return order
		}
		return a - b
	})
	line := func(values func(i int) string) {
		var b strings.Builder
		b.WriteString(indent)
		for n, i := range shown {
			value := values(i)
			if n == len(shown)-1 {
				b.WriteString(value)
				break
			}
			b.WriteString(value + strings.Repeat(" ", widths[i]-utf8.RuneCountInString(value)+2))
		}
		h.printf("%s\n", strings.TrimRight(b.String(), " "))
	}
	line(func(i int) string { return header(columns[i]) })
	for r := range rows {
		line(func(i int) string { return cells[r][i] })
	}
}

// columns are the declared columns for a top-level table or record, if any.
func (h *human) columns(top bool) []string {
	if !top || h.display == nil || len(h.display.Columns) == 0 {
		return nil
	}
	return h.display.Columns
}

// Columns that identify a row come first, then its state, then the rest. Timestamps
// and verification material come last.
var (
	identityColumns = []string{"id", "name", "slug", "hostname", "handle", "path", "title"}
	stateColumns    = []string{"status", "desired_state", "state", "kind", "type", "level", "role", "enabled", "result", "action"}
)

func columnRank(name string) int {
	switch {
	case slices.Contains(identityColumns, name):
		return 0
	case slices.Contains(stateColumns, name):
		return 1
	case name == "created" || name == "updated" || strings.HasSuffix(name, "_at") || strings.HasSuffix(name, "_since") ||
		strings.HasSuffix(name, "_token") || strings.HasSuffix(name, "_hash"):
		return 3
	default:
		return 2
	}
}

// object prints a record as aligned fields. Nested objects and lists are indented below
// their field.
func (h *human) object(object apiformat.Object, indent string, top bool) {
	if declared := h.columns(top); declared != nil {
		// Declared fields lead, in their order; the rest follow as the API sent them.
		ordered := slices.Clone(object)
		slices.SortStableFunc(ordered, func(a, b apiformat.Member) int {
			ia, ib := slices.Index(declared, a.Key), slices.Index(declared, b.Key)
			if ia < 0 {
				ia = len(declared)
			}
			if ib < 0 {
				ib = len(declared)
			}
			return ia - ib
		})
		object = ordered
	}
	width := 0
	for _, m := range object {
		if !slices.Contains(hiddenFields, m.Key) {
			width = max(width, utf8.RuneCountInString(m.Key))
		}
	}
	width = min(width, 24)
	for _, m := range object {
		if slices.Contains(hiddenFields, m.Key) {
			continue
		}
		label := indent + m.Key + strings.Repeat(" ", max(0, width-utf8.RuneCountInString(m.Key))) + "  "
		switch value := m.Value.(type) {
		case apiformat.Object:
			if len(value) == 0 {
				h.printf("%s-\n", label)
				continue
			}
			h.printf("%s%s\n", indent, m.Key)
			h.object(value, indent+"  ", false)
		case []any:
			if cellable(value) {
				h.printf("%s%s\n", label, scalar(value))
				continue
			}
			h.printf("%s%s\n", indent, m.Key)
			h.list(value, indent+"  ", false)
		case string:
			if strings.Contains(value, "\n") {
				h.printf("%s%s\n", indent, m.Key)
				for _, text := range strings.Split(strings.TrimRight(value, "\n"), "\n") {
					h.printf("%s  %s\n", indent, text)
				}
				continue
			}
			h.printf("%s%s\n", label, scalar(value))
		default:
			h.printf("%s%s\n", label, scalar(value))
		}
	}
}

// cellable reports whether a value fits in one table cell: a scalar or a list of scalars.
func cellable(value any) bool {
	switch value := value.(type) {
	case apiformat.Object:
		return false
	case []any:
		for _, item := range value {
			if !cellable(item) || isList(item) {
				return false
			}
		}
		return true
	default:
		return true
	}
}

func isList(value any) bool {
	_, ok := value.([]any)
	return ok
}

var pocketbaseTime = regexp.MustCompile(`^(\d{4}-\d\d-\d\d \d\d:\d\d:\d\d)(\.\d+)?Z$`)

// scalar formats a value for reading: blanks as "-", PocketBase timestamps without
// fractions, and lists joined by commas.
func scalar(value any) string {
	switch value := value.(type) {
	case nil:
		return "-"
	case string:
		if value == "" {
			return "-"
		}
		if m := pocketbaseTime.FindStringSubmatch(value); m != nil {
			return m[1] + " UTC"
		}
		return strings.ReplaceAll(value, "\n", " ")
	case bool:
		if value {
			return "yes"
		}
		return "no"
	case json.Number:
		return value.String()
	case []any:
		if len(value) == 0 {
			return "-"
		}
		parts := make([]string, len(value))
		for i, item := range value {
			parts[i] = scalar(item)
		}
		return strings.Join(parts, ", ")
	default:
		return fmt.Sprint(value)
	}
}

func header(name string) string {
	return strings.ToUpper(strings.ReplaceAll(name, "_", " "))
}

func truncate(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	runes := []rune(text)
	return string(runes[:limit-1]) + "…"
}
