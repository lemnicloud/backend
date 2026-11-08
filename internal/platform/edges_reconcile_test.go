package platform

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestSyncCaddyConfigSkipsUnchangedLoad(t *testing.T) {
	desired := []byte(`{"admin":{"listen":"127.0.0.1:2019"},"apps":{"http":{}}}`)
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		if r.Method != http.MethodGet || r.URL.Path != "/config/" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		// Different whitespace and object key order are still the same JSON config.
		_, _ = io.WriteString(w, `{"apps":{"http":{}},"admin":{"listen":"127.0.0.1:2019"}}`)
	}))
	defer srv.Close()

	loaded, err := syncCaddyConfig(context.Background(), srv.URL, desired)
	if err != nil {
		t.Fatal(err)
	}
	if loaded {
		t.Fatal("unchanged config was sent to /load")
	}
	if got := strings.Join(requests, ", "); got != "GET /config/" {
		t.Fatalf("requests = %s", got)
	}
}

func TestSyncCaddyConfigLoadsDriftedConfig(t *testing.T) {
	desired := []byte(`{"admin":{"listen":"127.0.0.1:2019"},"apps":{"http":{}}}`)
	var requests []string
	var loadedBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/config/":
			_, _ = io.WriteString(w, `{"admin":{"listen":"127.0.0.1:2019"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/load":
			loadedBody, _ = io.ReadAll(r.Body)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	loaded, err := syncCaddyConfig(context.Background(), srv.URL, desired)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded {
		t.Fatal("drifted config was not sent to /load")
	}
	if got := strings.Join(requests, ", "); got != "GET /config/, POST /load" {
		t.Fatalf("requests = %s", got)
	}
	equal, err := equalJSON(loadedBody, desired)
	if err != nil || !equal {
		t.Fatalf("loaded body = %s, error = %v", loadedBody, err)
	}
}

func TestSyncCaddyConfigDoesNotLoadUnreadableCurrentConfig(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		_, _ = io.WriteString(w, `{not json`)
	}))
	defer srv.Close()

	loaded, err := syncCaddyConfig(context.Background(), srv.URL, []byte(`{"admin":{}}`))
	if err == nil || !strings.Contains(err.Error(), "invalid active JSON") {
		t.Fatalf("error = %v", err)
	}
	if loaded {
		t.Fatal("unreadable active config was overwritten")
	}
	if got := strings.Join(requests, ", "); got != "GET /config/" {
		t.Fatalf("requests = %s", got)
	}
}

func TestRunnerHeartbeatDoesNotWakeEdgeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "p", "cpu_overcommit": 1, "memory_overcommit": 1})
	runner := mustCreate(t, app, "runners", map[string]any{
		"name": "r1", "pool": pool.Id, "status": "ready",
		"password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef",
	})

	runnerChanged := p.notifier.wait()
	edgeChanged := p.edgeNotifier.wait()
	runner, _ = app.FindRecordById("runners", runner.Id)
	runner.Set("last_heartbeat", types.NowDateTime())
	runner.Set("applied_revision", 7)
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	select {
	case <-runnerChanged:
	default:
		t.Fatal("heartbeat did not wake runner watches")
	}
	select {
	case <-edgeChanged:
		t.Fatal("heartbeat woke the edge reconciler")
	default:
	}
}

func TestOnlyEdgeRelevantChangesWakeEdgeReconciler(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)

	edgeChanged := p.edgeNotifier.wait()
	mustCreate(t, app, "platform_config", map[string]any{
		"key": "monitoring.public_url", "scope": "global", "value": "https://monitor.example",
	})
	select {
	case <-edgeChanged:
		t.Fatal("monitoring-only config woke the edge reconciler")
	default:
	}
	mustCreate(t, app, "platform_config", map[string]any{
		"key": "services.domain", "scope": "global", "value": "apps.example",
	})
	select {
	case <-edgeChanged:
	default:
		t.Fatal("services domain did not wake the edge reconciler")
	}

	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	if err != nil || len(cells) == 0 {
		t.Fatalf("deployment cells: %v, %v", cells, err)
	}
	edgeChanged = p.edgeNotifier.wait()
	setCellState(t, app, cells[0], "running", "100.96.1.3")
	select {
	case <-edgeChanged:
	default:
		t.Fatal("cell readiness did not wake the edge reconciler")
	}

	edgeChanged = p.edgeNotifier.wait()
	cell, _ := app.FindRecordById("cells", cells[0].Id)
	cell.Set("restarts", cell.GetInt("restarts")+1)
	cell.Set("last_exit_reason", "test")
	if err := app.Save(cell); err != nil {
		t.Fatal(err)
	}
	select {
	case <-edgeChanged:
		t.Fatal("cell diagnostics woke the edge reconciler")
	default:
	}

	edgeChanged = p.edgeNotifier.wait()
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("logs_account_id", ns.GetInt("logs_account_id")+100)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	select {
	case <-edgeChanged:
	default:
		t.Fatal("namespace log account did not wake the edge reconciler")
	}
}
