package platform

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/internal/abcli"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// TestAbcliCommands runs abcli commands against the real API, by name, the way MCP runs them.
func TestAbcliCommands(t *testing.T) {
	app := newApp(t)
	service, _, runner := deployFixture(t, app, 1)
	namespace := service.GetString("namespace")
	session := userToken(t, app, "erin")
	key := issueKey(t, app, session, namespace, levelDelete)

	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := abcli.NewClient(server.URL, key.Token, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	run := func(want string, args ...string) string {
		t.Helper()
		out, err := abcli.Run(ctx, append(args, "--format", "json"), client, abcli.Options{MaxWait: time.Second})
		if err != nil {
			t.Fatalf("abcli %s: %v", strings.Join(args, " "), err)
		}
		if !strings.Contains(out, want) {
			t.Fatalf("abcli %s: want %q in %s", strings.Join(args, " "), want, out)
		}
		return out
	}
	fail := func(want string, args ...string) {
		t.Helper()
		_, err := abcli.Run(ctx, args, client, abcli.Options{})
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("abcli %s: want error %q, got %v", strings.Join(args, " "), want, err)
		}
	}

	run("hello", "service", "list")
	run(`"url"`, "service", "show", "hello", "--no-check")
	run(`"cell_count": 3`, "service", "scale", "hello", "3")
	run(`"desired_state": "stopped"`, "service", "stop", "hello")
	run(`"kind": "namespace key"`, "whoami")
	run(`"slug"`, "namespace", "show")
	run(`"items"`, "namespace", "activity")
	fail("No service", "service", "show", "nothing")

	run(`"changed": true`, "env", "set", "hello", "A=1", "TOKEN=s=cret", "--secret", "TOKEN")
	run(`"changed": true`, "env", "set", "hello", "B=2")
	out := run(`"key": "TOKEN"`, "env", "list", "hello")
	if !strings.Contains(out, `"key": "A"`) || !strings.Contains(out, `"key": "B"`) {
		t.Fatalf("env set replaced variables: %s", out)
	}
	run(`"changed": true`, "env", "unset", "hello", "A")
	fail("marked with --secret", "env", "set", "hello", "C=1", "--secret", "D")

	run(`"version": 1`, "release", "list", "hello")
	run(`"commit_sha": "abc123"`, "release", "show", "hello", "v1")
	run(`"items"`, "deployment", "list", "hello")

	run(`"ip_range": "10.1.0.0/24"`, "network", "create", "backend")
	run(`"backend"`, "network", "list")
	run(`"items"`, "network", "services", "backend")
	run(``, "network", "delete", "backend", "--yes")

	run(`"name": "deploy-token"`, "secret", "create", "deploy-token", "--kind", "git_https", "--username", "u", "--password", "p")
	run(`deploy-token`, "secret", "list")
	run(`"name": "deploy-key"`, "secret", "update", "Deploy-Token", "--name", "deploy-key")
	run(``, "secret", "delete", "deploy-key", "--yes")

	run(`"name": "main"`, "webhook", "create", "hello", "main", "--kind", "github")
	run(`main`, "webhook", "list", "hello")
	run(``, "webhook", "rotate", "hello", "main")
	run(``, "webhook", "delete", "hello", "main", "--yes")

	run(`erin`, "member", "list")
	run(`"slug"`, "runtime", "list")
	run(`ax1`, "tier", "list")
	run(`"`, "platform", "info")
	run(`"items"`, "api", "GET", "/api/collections/services/records")
	run(`"items"`, "action", "runs", "hello")

	// Create a service from the runtime's defaults, by runtime slug and tier name.
	run(`"name": "worker1"`, "service", "create", "worker1", "--runtime", "none", "--tier", "ax1", "--repo", "https://git.example.com/api.git", "--start", "./api", "--port", "8080")
	fail("Tiers for none: ax1", "service", "create", "worker2", "--runtime", "none")
	out = run(`"slot": 1`, "service", "update", "worker1", "--additional-port-1", "8443:admin", "--additional-port-2", "9100")
	if !strings.Contains(out, `"label": "admin"`) || !strings.Contains(out, `"slot": 2`) {
		t.Fatalf("additional ports: %s", out)
	}
	out = run(`"slot": 1`, "service", "update", "worker1", "--no-additional-port-2")
	if strings.Contains(out, `"slot": 2`) {
		t.Fatalf("slot 2 not removed: %s", out)
	}
	fail("PORT:LABEL", "service", "update", "worker1", "--additional-port-3", "web")
	fail("isn't built", "service", "deploy", "worker1")

	// A runtime's required variables start at their defaults; one without a default must be given.
	rt, _ := app.FindRecordById("runtimes", service.GetString("runtime"))
	rt.Set("required_envs", map[string]any{
		"DB_PATH":   map[string]any{"default": "/srv/data/app.db", "description": "Database path."},
		"APP_TOKEN": map[string]any{"secret": true, "immutable": true, "description": "Signing key."},
	})
	rt.Set("required_mount_path", "data")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	fail("needs a value for APP_TOKEN", "service", "create", "worker3", "--runtime", "none", "--tier", "ax1", "--start", "./w")
	if s, _ := app.FindFirstRecordByData("services", "name", "worker3"); s != nil {
		t.Fatal("a service was created before its required variables were checked")
	}
	run(`"name": "worker3"`, "service", "create", "worker3", "--runtime", "none", "--tier", "ax1", "--repo", "https://git.example.com/w.git", "--start", "./w", "--env", "APP_TOKEN=s3cret", "--env", "EXTRA=1")
	out = run(`"key": "DB_PATH"`, "env", "list", "worker3")
	if !strings.Contains(out, `"value": "/srv/data/app.db"`) || !strings.Contains(out, `"key": "APP_TOKEN"`) || strings.Contains(out, "s3cret") || !strings.Contains(out, `"key": "EXTRA"`) {
		t.Fatalf("variables after create: %s", out)
	}

	run(`"path": "/api"`, "route", "add", "hello", "/api", "--to", "worker1", "--strip")
	run(`"/api"`, "route", "list", "hello")
	run(``, "route", "remove", "hello", "/api", "--yes")

	setConfig(t, app, "edge.tls_ask_url", "http://127.0.0.1:3000/internal/tls/ask")
	setConfig(t, app, "services.domain", "apps.example.com")
	run(`"hostname": "www.example.com"`, "domain", "add", "hello", "www.example.com")
	run(`www.example.com`, "domain", "list", "hello")
	run(``, "domain", "remove", "www.example.com", "--yes")

	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	nsRecord, _ := app.FindRecordById("namespaces", namespace)
	nsRecord.Set("credits", 1000000)
	if err := app.UnsafeWithoutHooks().Save(nsRecord); err != nil {
		t.Fatal(err)
	}
	run(`"mount_path": "data"`, "volume", "create", "data", "--service", "worker1", "--size", "512")
	run(`"data"`, "volume", "list")
	run(`"items"`, "snapshot", "list", "data")
	run(`"name": "nightly"`, "job", "create", "nightly", "--kind", "snapshot", "--volume", "data", "--schedule", "0 3 * * *", "--keep-last", "7")
	run(`nightly`, "job", "list")
	run(`"expression": "0 4 * * *"`, "job", "update", "nightly", "--schedule", "0 4 * * *")
	run(``, "job", "delete", "nightly", "--yes")
	fail("Detach this volume", "volume", "delete", "data", "--yes")
	run(`"service": ""`, "volume", "update", "data", "--service", "")
	run(``, "volume", "delete", "data", "--yes")

	fail("--yes", "service", "delete", "hello")
	run(`"deleted": "hello"`, "service", "delete", "hello", "--yes")
}
