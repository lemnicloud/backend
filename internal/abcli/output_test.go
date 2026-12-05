package abcli

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"angelcloud/backend/internal/apiformat"
)

const servicePage = `{"page":1,"perPage":30,"totalItems":2,"totalPages":1,"items":[` +
	`{"collectionId":"pbc_1","collectionName":"services","id":"svc000000000001","name":"hello","type":"web","desired_state":"running","cell_count":1,"edge_configs":[],"stay_current":true,"created":"2026-11-30 10:00:00.000Z","additional_ports":[{"slot":1,"port":9000}]},` +
	`{"collectionId":"pbc_1","collectionName":"services","id":"svc000000000002","name":"worker","type":"worker","desired_state":"stopped","cell_count":0,"edge_configs":["edge1","edge2"],"stay_current":false,"created":"","additional_ports":null}]}`

func render(t *testing.T, body, format string, width int) string {
	t.Helper()
	var out bytes.Buffer
	result := Result{Body: io.NopCloser(strings.NewReader(body)), ContentType: "application/json"}
	if err := Render(&out, result, format, width); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func TestHumanTable(t *testing.T) {
	got := render(t, servicePage, FormatHuman, 200)
	want := "ID               NAME    TYPE    DESIRED STATE  CELL COUNT  EDGE CONFIGS  STAY CURRENT  CREATED\n" +
		"svc000000000001  hello   web     running        1           -             yes           2026-11-30 10:00:00 UTC\n" +
		"svc000000000002  worker  worker  stopped        0           edge1, edge2  no            -\n" +
		"\nPage 1 of 1, 2 items\n"
	if got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	narrow := render(t, servicePage, FormatHuman, 40)
	if !strings.HasPrefix(narrow, "ID               NAME    TYPE\n") || strings.Contains(narrow, "more column") {
		t.Fatalf("narrow table:\n%s", narrow)
	}
	// Identity and state win the width over long fields that come first in the record.
	domains := `{"items":[{"certificate_issuer":"Let's Encrypt R11 intermediate","certificate_names":["app.example.org","www.app.example.org"],` +
		`"verification_token":"a5b6c7d8e9f0a1b2c3d4e5f6","id":"dom000000000001","hostname":"app.example.org","status":"active",` +
		`"created":"2026-11-30 10:00:00.000Z","verified_at":"2026-11-30 10:05:00.000Z"}]}`
	got = render(t, domains, FormatHuman, 80)
	if !strings.HasPrefix(got, "ID               HOSTNAME         STATUS") || strings.Contains(got, "more column") {
		t.Fatalf("domain table:\n%s", got)
	}
}

func TestHumanRecordAndText(t *testing.T) {
	record := `{"collectionName":"services","id":"svc1","name":"hello","limits":{"cpu":0.25,"memory_mb":256},"ports":[{"slot":1,"port":9000}],"notes":"line one\nline two"}`
	want := "id      svc1\nname    hello\nlimits\n  cpu        0.25\n  memory_mb  256\nports\n  SLOT  PORT\n  1     9000\nnotes\n  line one\n  line two\n"
	if got := render(t, record, FormatHuman, 120); got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
	if got := render(t, `{"log":"step 1\nstep 2\n"}`, FormatHuman, 120); got != "step 1\nstep 2\n" {
		t.Fatalf("a log should print as text, got %q", got)
	}
	if got := render(t, `{"items":[],"next_cursor":"abc"}`, FormatHuman, 120); got != "No results.\n\nMore results: --cursor abc\n" {
		t.Fatalf("cursor page: %q", got)
	}
	if got := render(t, ``, FormatHuman, 120); got != "Done.\n" {
		t.Fatalf("empty body: %q", got)
	}
	if got := render(t, `{"a":1,"b":[2]}`, FormatJSON, 120); got != "{\n  \"a\": 1,\n  \"b\": [\n    2\n  ]\n}\n" {
		t.Fatalf("json: %q", got)
	}
}

// The terminal asks the API for yaml and toon, and draws human output from JSON.
func TestTerminalFormats(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		format := apiformat.Negotiate(r.Header.Get("Accept"))
		body, _ := apiformat.Encode([]byte(servicePage), format)
		if r.URL.Path == "/api/collections/services/records/svcmissing00000" {
			format = apiformat.Negotiate(r.Header.Get("Accept"))
			body, _ = apiformat.Encode([]byte(`{"status":404,"message":"Service not found.","data":{}}`), format)
			w.Header().Set("Content-Type", format.MediaType())
			w.WriteHeader(404)
			w.Write(body)
			return
		}
		w.Header().Set("Content-Type", format.MediaType())
		w.Write(body)
	}))
	defer server.Close()
	run := func(env string, args ...string) (string, error) {
		t.Setenv(FormatEnv, env)
		command, err := NewTerminalCommand("test", server.URL, "test-key", "")
		if err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		command.SetArgs(args)
		command.SetOut(&out)
		command.SetErr(io.Discard)
		err = command.Execute()
		return out.String(), err
	}
	for _, test := range []struct {
		env  string
		args []string
		want string
	}{
		{"", []string{"services", "list"}, "NAME    ID               TYPE"},
		{"", []string{"services", "list", "--format", "json"}, "\"perPage\": 30,"},
		{"", []string{"services", "list", "--format", "yaml"}, "  - collectionId: pbc_1\n"},
		{"", []string{"--format", "toon", "services", "list"}, "items[2]:"},
		{"toon", []string{"services", "list"}, "items[2]:"},
		{"toon", []string{"services", "list", "--format", "human"}, "Page 1 of 1, 2 items"},
	} {
		got, err := run(test.env, test.args...)
		if err != nil || !strings.Contains(got, test.want) {
			t.Errorf("%s %v: want %q in:\n%s(error %v)", test.env, test.args, test.want, got, err)
		}
	}
	if _, err := run("", "services", "list", "--format", "xml"); !errors.Is(err, ErrUsage) {
		t.Errorf("an unknown format should be a usage error, got %v", err)
	}
	if _, err := run("csv", "services", "list"); !errors.Is(err, ErrUsage) {
		t.Errorf("an unknown %s should be a usage error, got %v", FormatEnv, err)
	}
	// API errors are explained whatever format was asked for.
	if _, err := run("yaml", "services", "get", "svcmissing00000"); err == nil || err.Error() != "HTTP 404: Service not found." {
		t.Errorf("yaml error: %v", err)
	}
}

func TestDataFormats(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		path := dir + "/" + name
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		return "@" + path
	}
	for data, want := range map[string]string{
		`{"name":"a","cell_count":2}`:                `{"name":"a","cell_count":2}`,
		"name: a\ncell_count: 2\n":                   `{"name":"a","cell_count":2}`,
		write("body.yaml", "name: a\nports: [1]\n"):  `{"name":"a","ports":[1]}`,
		write("body.toon", "name: a\nports[1]: 1\n"): `{"name":"a","ports":[1]}`,
	} {
		raw, err := dataArgument(data, strings.NewReader(""))
		if err != nil || !sameJSONText(string(raw), want) {
			t.Errorf("%q: got %s (%v), want %s", data, raw, err, want)
		}
	}
	if _, err := dataArgument(write("body.json", "name: a\n"), strings.NewReader("")); !errors.Is(err, ErrUsage) {
		t.Errorf("a .json file must contain JSON, got %v", err)
	}
}

func sameJSONText(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}

// Human output names related records instead of showing their IDs, in the declared order.
func TestHumanResolvesRelations(t *testing.T) {
	catalog, err := loadCatalog()
	if err != nil {
		t.Fatal(err)
	}
	list := catalog.commands["services list"]
	page := `{"page":1,"perPage":30,"totalItems":2,"totalPages":1,"items":[` +
		`{"collectionId":"c","collectionName":"services","build_cache_generation":1,"cell_count":1,"desired_state":"running","edge_configs":["e1","e2"],"id":"svc000000000001","name":"hello","network":"","ref":"main","runtime":"rt1","tier":"tr1","type":"web","release":"rel1","updated":"2026-11-30 10:00:00.000Z",` +
		`"expand":{"runtime":{"name":"node22"},"tier":{"name":"ax1"},"release":{"version":3},"edge_configs":[{"name":"default"},{"name":"waf"}]}},` +
		`{"collectionId":"c","collectionName":"services","build_cache_generation":0,"cell_count":0,"desired_state":"stopped","edge_configs":[],"id":"svc000000000002","name":"worker","network":"net1","ref":"main","runtime":"rt1","tier":"tr2","type":"worker","release":"","updated":"2026-11-30 11:00:00.000Z",` +
		`"expand":{"runtime":{"name":"node22"}}}]}`
	var out bytes.Buffer
	result := Result{Body: io.NopCloser(strings.NewReader(page)), ContentType: "application/json", Display: list.Display}
	if err := Render(&out, result, FormatHuman, 200); err != nil {
		t.Fatal(err)
	}
	want := "NAME    ID               TYPE    DESIRED STATE  CELL COUNT  REF   RUNTIME  TIER  NETWORK  RELEASE  UPDATED\n" +
		"hello   svc000000000001  web     running        1           main  node22   ax1   -        3        2026-11-30 10:00:00 UTC\n" +
		"worker  svc000000000002  worker  stopped        0           main  node22   -     -        -        2026-11-30 11:00:00 UTC\n" +
		"\nPage 1 of 1, 2 items\n"
	if out.String() != want {
		t.Fatalf("got:\n%s\nwant:\n%s", &out, want)
	}
	if strings.Contains(out.String(), "rt1") || strings.Contains(out.String(), "net1") || strings.Contains(out.String(), "BUILD CACHE") {
		t.Fatal("relation IDs or undeclared columns leaked into the table")
	}

	record := `{"collectionName":"services","build_script":"","edge_configs":["e1","e2"],"id":"svc1","name":"hello","runtime":"rt1","type":"web",` +
		`"expand":{"runtime":{"name":"node22"},"edge_configs":[{"name":"default"},{"name":"waf"}]}}`
	out.Reset()
	result = Result{Body: io.NopCloser(strings.NewReader(record)), ContentType: "application/json", Display: catalog.commands["services get"].Display}
	if err := Render(&out, result, FormatHuman, 200); err != nil {
		t.Fatal(err)
	}
	if out.String() != "name          hello\nid            svc1\ntype          web\nruntime       node22\nbuild_script  -\nedge_configs  default, waf\n" {
		t.Fatalf("record:\n%s", &out)
	}
}
