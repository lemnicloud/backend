package abcli

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/internal/apiformat"
)

func TestCommandDefinitions(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range commands {
		name := displayName(c)
		if seen[name] {
			t.Errorf("%s is defined twice", name)
		}
		seen[name] = true
		if c.Short == "" || c.Run == nil || len(c.Examples) == 0 {
			t.Errorf("%s needs a summary, a Run, and an example", name)
		}
		if c.Noun != "" && !strings.Contains(strings.Join(c.Examples, "\n"), c.Noun+" "+c.Verb) {
			t.Errorf("%s has no example of itself", name)
		}
		switch c.Level {
		case LevelRead, LevelWrite, LevelDelete:
		default:
			t.Errorf("%s has level %q", name, c.Level)
		}
		if c.Level == LevelDelete && !strings.Contains(strings.Join(c.Examples, " "), "--yes") {
			t.Errorf("%s deletes, so its example should pass --yes", name)
		}
		for i, a := range c.Args {
			if a.Variadic && i != len(c.Args)-1 {
				t.Errorf("%s: only the last argument can repeat", name)
			}
		}
		for _, e := range c.Examples {
			problems, _ := CheckSkillCommands("`" + e + "`")
			for _, p := range problems {
				t.Errorf("%s example %q: %s", name, e, p)
			}
		}
	}
	for _, n := range nouns {
		if len(nounCommands(n.Name)) == 0 {
			t.Errorf("noun %s has no commands", n.Name)
		}
	}
}

func TestTerminalTree(t *testing.T) {
	root, err := NewTerminalCommand("test", "", "key", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"service", "deploy"}, {"services", "list"}, {"env", "set"}, {"whoami"}, {"api"}} {
		leaf, _, err := root.Find(args)
		if err != nil || leaf == nil || leaf == root {
			t.Errorf("%v does not resolve: %v", args, err)
		}
	}
}

func TestGlobalFlags(t *testing.T) {
	client, err := NewClient("http://127.0.0.1:1", "key", "ns0000000000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	format := FormatHuman
	x := &ctx{client: client, format: FormatHuman, interactive: true, rootFormat: &format,
		args: []string{"--namespace=lemniskett", "pg", "admin.password"}}
	if err := x.parseGlobalFlags(); err != nil {
		t.Fatal(err)
	}
	if x.client.selection != "lemniskett" || strings.Join(x.args, " ") != "pg admin.password" {
		t.Fatalf("leading namespace: selection = %q, args = %v", x.client.selection, x.args)
	}
	x.args = []string{"--format", "json", "--namespace", "other", "pg", "admin.password"}
	if err := x.parseGlobalFlags(); err != nil {
		t.Fatal(err)
	}
	if x.client.selection != "other" || x.format != FormatJSON || format != FormatJSON || strings.Join(x.args, " ") != "pg admin.password" {
		t.Fatalf("leading globals: selection = %q, format = %q, args = %v", x.client.selection, x.format, x.args)
	}
	// Anywhere before "--" selects it, as for every other command.
	for _, args := range [][]string{
		{"pg", "admin.password", "--namespace", "middle", "--password", "x"},
		{"pg", "-n", "middle", "admin.password", "--password", "x"},
		{"pg", "admin.password", "--password", "x", "-n=middle"},
	} {
		x.client = client
		x.args = args
		if err := x.parseGlobalFlags(); err != nil {
			t.Fatal(err)
		}
		if x.client.selection != "middle" || strings.Join(x.args, " ") != "pg admin.password --password x" {
			t.Fatalf("%v: selection = %q, args = %v", args, x.client.selection, x.args)
		}
	}
	// After "--" it is data.
	x.client = client
	x.args = []string{"pg", "admin.password", "--", "--namespace", "data"}
	if err := x.parseGlobalFlags(); err != nil {
		t.Fatal(err)
	}
	if x.client.selection != "" || strings.Join(x.args, " ") != "pg admin.password -- --namespace data" {
		t.Fatalf("after --: selection = %q, args = %v", x.client.selection, x.args)
	}
	x.args = []string{"pg", "admin.password", "--namespace"}
	if err := x.parseGlobalFlags(); err == nil {
		t.Fatal("--namespace without a value was accepted")
	}
}

func TestHostedLevelGate(t *testing.T) {
	client, err := NewClient("http://127.0.0.1:1", "key", "ns0000000000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tc := range []struct {
		level string
		args  []string
		want  string
	}{
		{LevelRead, []string{"service", "deploy", "web"}, MCPWriteTool},
		{LevelWrite, []string{"service", "delete", "web", "--yes"}, MCPDeleteTool},
		{LevelRead, []string{"api", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelWrite, []string{"api", "GET", "/api/x"}, MCPReadTool},
		// A global flag before or after the command never stands in for the method.
		{LevelWrite, []string{"--namespace", "prod", "api", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelWrite, []string{"--namespace=prod", "api", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelWrite, []string{"-n", "api", "api", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelWrite, []string{"api", "--namespace", "prod", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelWrite, []string{"--format", "json", "api", "DELETE", "/api/x"}, MCPDeleteTool},
		{LevelRead, []string{"--namespace", "prod", "api", "POST", "/api/x"}, MCPWriteTool},
	} {
		if _, err := Run(ctx, tc.args, client, Options{Level: tc.level}); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v with %s: want %s in error, got %v", tc.args, tc.level, tc.want, err)
		}
	}
	// A leading namespace leaves a read a read.
	for _, args := range [][]string{{"--namespace", "prod", "api", "GET", "/api/x"}, {"-n", "prod", "api", "-f", "a=1", "GET", "/api/x"}} {
		if _, err := Run(ctx, args, client, Options{Level: LevelRead}); err != nil && strings.Contains(err.Error(), "Run it with") {
			t.Errorf("%v under the read tool: %v", args, err)
		}
	}
	// Help runs under any tool.
	if out, err := Run(ctx, []string{"service", "deploy", "--help"}, client, Options{Level: LevelRead}); err != nil || !strings.Contains(out, "--detach") {
		t.Errorf("help: %v %s", err, out)
	}
}

func TestDiscovery(t *testing.T) {
	raw, err := DiscoverCommands("service create")
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := apiformat.Decode(raw, apiformat.TOON)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"--runtime"`, `"--additional-port-1"`, MCPWriteTool, `"example_args"`} {
		if !strings.Contains(string(decoded), want) {
			t.Errorf("service create discovery lacks %s: %s", want, decoded)
		}
	}
	if got := splitExample(`job create nightly --schedule "0 3 * * *" --keep-last 7`); len(got) != 7 || got[4] != "0 3 * * *" {
		t.Errorf("splitExample: %q", got)
	}
}

func TestKeyValues(t *testing.T) {
	pairs, err := keyValues([]string{"A=1", "URL=postgres://u:p@h/db?x=y"})
	if err != nil || pairs[1][1] != "postgres://u:p@h/db?x=y" {
		t.Fatalf("%v %v", pairs, err)
	}
	if _, err := keyValues([]string{"=x"}); err == nil {
		t.Fatal("accepted an empty key")
	}
}

func TestJoinBoolValues(t *testing.T) {
	flags := []flag{{Name: "create-database", Kind: kindBool}, {Name: "name", Kind: kindString}}
	got := joinBoolValues([]string{"db", "user.create", "--create-database", "false", "--name", "true"}, flags)
	if strings.Join(got, " ") != "db user.create --create-database=false --name true" {
		t.Fatalf("%q", got)
	}
}

func TestBoundFields(t *testing.T) {
	var ops operationsList
	ops.Descriptor.Tables = map[string]opTable{"users": {RowActions: map[string]json.RawMessage{"user.delete": json.RawMessage(`{"label":"Delete","bind":{"username":"name"}}`)}}}
	if b := boundFields(&ops, "users", "user.delete"); !b["username"] || len(b) != 1 {
		t.Fatalf("%v", b)
	}
	if b := boundFields(&ops, "", "user.delete"); len(b) != 0 {
		t.Fatalf("%v", b)
	}
}

// Work that outlives the hosted wait says so and returns the exact arguments that keep following it.
func TestStillRunningGivesNext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/resolve"):
			_, _ = w.Write([]byte(`{"id":"dep1","service":"svc1"}`))
		case r.URL.Path == "/api/collections/deployments/records/dep1":
			_, _ = w.Write([]byte(`{"id":"dep1","status":"rolling_out","events":[{"at":"t","message":"Starting new cells"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := pollInterval
	pollInterval = 10 * time.Millisecond
	defer func() { pollInterval = old }()
	client, err := NewClient(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1), "key", "ns0000000000001", nil)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Run(context.Background(), []string{"deployment", "show", "web", "--wait", "--format", "json"}, client, Options{Level: LevelRead, MaxWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Finished   *bool
		Status     string
		Message    string
		Next       []string
		Deployment struct{ ID string }
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got.Finished == nil || *got.Finished || got.Status != "rolling_out" || strings.Join(got.Next, " ") != "deployment show web dep1 --wait" ||
		got.Deployment.ID != "dep1" || !strings.Contains(got.Message, "succeeded or failed") {
		t.Fatalf("%s", out)
	}
}

// One argument reaches the shell as written; several are quoted one by one.
func TestExecCommandLine(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"ls -la | wc -l"}, "ls -la | wc -l"},
		{[]string{"php", "artisan", "migrate", "--force"}, "php artisan migrate --force"},
		{[]string{"echo", "it's here", "$HOME"}, `echo 'it'\''s here' '$HOME'`},
		{[]string{"printf", ""}, "printf ''"},
	} {
		if got := execCommandLine(tc.args); got != tc.want {
			t.Errorf("%q = %q, want %q", tc.args, got, tc.want)
		}
	}
}
