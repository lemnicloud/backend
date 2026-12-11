package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func githubChecksTestApp(t *testing.T, handler http.HandlerFunc) scheduleFixture {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	previous := github.APIBase
	github.APIBase = server.URL
	t.Cleanup(func() { github.APIBase = previous })
	f := newScheduleFixture(t)
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": githubTestKey(t), "webhook_secret": githubWebhookSecret,
		"redirect_url": "https://console.example/app/github/callback",
	}})
	return f
}

func githubChecksService(t *testing.T, f scheduleFixture, name, installation, repoID, repo string) *core.Record {
	t.Helper()
	existing, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	return mustCreate(t, f.app, "services", map[string]any{
		"namespace": f.ns.Id, "name": name, "type": "web", "runtime": existing.GetString("runtime"),
		"tier": existing.GetString("tier"), "entrypoint": "./bin/" + name, "port": 3000,
		"git_provider": "github", "git_installation": installation, "git_repo_id": repoID,
		"git_repo": repo, "git_default_branch": "main", "repo_url": "https://github.com/" + repo + ".git",
		"ref": "main", "auto_deploy": true,
	})
}

// The sweep reconciles every recent deploy of a GitHub service itself, past the wake
// channel's buffer, and leaves other services' deployments alone.
func TestGitHubCheckSweepReconcilesPastWakeBuffer(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var mu sync.Mutex
	created := 0
	f := githubChecksTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/app/installations/8101/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_sweep","expires_at":"`+expires+`"}`)
		case strings.HasSuffix(r.URL.Path, "/check-runs") && r.Method == http.MethodGet:
			io.WriteString(w, `{"total_count":0,"check_runs":[]}`)
		case r.URL.Path == "/repos/acme-org/sweep/check-runs" && r.Method == http.MethodPost:
			mu.Lock()
			created++
			id := created
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{"id": id})
		default:
			t.Errorf("unexpected GitHub path %s %s", r.Method, r.URL.Path)
		}
	})
	service := githubChecksService(t, f, "sweep", "8101", "8102", "acme-org/sweep")
	commit := "89abcdef0123456789abcdef0123456789abcdef"
	release := mustCreate(t, f.app, "releases", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "version": 1, "status": "building",
		"runner": f.runner.Id, "commit_sha": commit, "pinned": true, "ref": commit,
		"reason": "deploy", "dataset": "keep",
	})
	const total = 300
	for range total {
		mustCreate(t, f.app, "deployments", map[string]any{
			"service": service.Id, "namespace": f.ns.Id, "release": release.Id,
			"kind": "deploy", "status": "building",
		})
	}
	hello, _ := f.app.FindFirstRecordByData("services", "name", "hello")
	helloRelease, _ := f.app.FindFirstRecordByData("releases", "service", hello.Id)
	gitDeployment := mustCreate(t, f.app, "deployments", map[string]any{
		"service": hello.Id, "namespace": f.ns.Id, "release": helloRelease.Id, "kind": "deploy", "status": "building",
	})
	cutoff := types.NowDateTime().Add(-24 * time.Hour)
	ids, err := githubCheckSweepIDs(f.app, cutoff, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == gitDeployment.Id {
			t.Fatal("the sweep includes a Git service's deployment")
		}
	}

	f.p.sweepGitHubChecks(context.Background())
	mu.Lock()
	got := created
	mu.Unlock()
	if got != total {
		t.Fatalf("created %d check runs, want %d", got, total)
	}
	missing, err := f.app.CountRecords("deployments", dbx.NewExp("service = {:s} AND github_check_state != 'in_progress'", dbx.Params{"s": service.Id}))
	if err != nil || missing != 0 {
		t.Fatalf("%d deployments without a check (%v)", missing, err)
	}

	// A cancelled context stops the sweep.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f.p.sweepGitHubChecks(ctx)
}

// A check run created while its service is being deleted is cancelled, not left in progress.
func TestGitHubCheckCreatedDuringServiceDeleteIsCancelled(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var mu sync.Mutex
	var deleteService func()
	var patched map[string]any
	f := githubChecksTestApp(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/app/installations/8201/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_race","expires_at":"`+expires+`"}`)
		case strings.HasSuffix(r.URL.Path, "/check-runs") && r.Method == http.MethodGet:
			io.WriteString(w, `{"total_count":0,"check_runs":[]}`)
		case r.URL.Path == "/repos/acme-org/race/check-runs" && r.Method == http.MethodPost:
			// The service is deleted while GitHub creates the run.
			deleteService()
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":88}`)
		case r.URL.Path == "/repos/acme-org/race/check-runs/88" && r.Method == http.MethodPatch:
			mu.Lock()
			_ = json.NewDecoder(r.Body).Decode(&patched)
			mu.Unlock()
			io.WriteString(w, `{"id":88}`)
		default:
			t.Errorf("unexpected GitHub path %s %s", r.Method, r.URL.Path)
		}
	})
	service := githubChecksService(t, f, "race", "8201", "8202", "acme-org/race")
	deleteService = func() {
		if err := f.app.Delete(service); err != nil {
			t.Errorf("delete service: %v", err)
		}
	}
	commit := "0123456789abcdef0123456789abcdef01234567"
	release := mustCreate(t, f.app, "releases", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "version": 1, "status": "building",
		"runner": f.runner.Id, "commit_sha": commit, "pinned": true, "ref": commit,
		"reason": "deploy", "dataset": "keep",
	})
	deployment := mustCreate(t, f.app, "deployments", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "release": release.Id, "kind": "deploy", "status": "building",
	})
	f.p.reconcileGitHubCheck(context.Background(), deployment.Id)
	f.p.githubBackground.Wait()
	mu.Lock()
	defer mu.Unlock()
	if patched == nil || patched["status"] != "completed" || patched["conclusion"] != "cancelled" {
		t.Fatalf("cancel body = %+v", patched)
	}
}
