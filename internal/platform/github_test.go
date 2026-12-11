package platform

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func githubTestKey(t *testing.T) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(block))
}

func TestGitHubAppConfig(t *testing.T) {
	app := newApp(t)
	pemKey := githubTestKey(t)
	valid := map[string]any{
		"app_id":         12345,
		"slug":           "angelbase",
		"client_id":      "Iv1.test",
		"client_secret":  "client-secret-canary",
		"private_key":    pemKey,
		"webhook_secret": "0123456789abcdef",
		"redirect_url":   "https://console.example/app/github/callback",
	}
	if _, err := githubApp(app); err == nil {
		t.Fatal("missing config enabled GitHub")
	}
	invalid := []map[string]any{
		{},
		{"app_id": 0, "slug": "angelbase", "client_id": "id", "client_secret": "secret", "private_key": pemKey, "webhook_secret": "0123456789abcdef", "redirect_url": "https://console.example/callback"},
		{"app_id": 1, "slug": "Bad Slug", "client_id": "id", "client_secret": "secret", "private_key": pemKey, "webhook_secret": "0123456789abcdef", "redirect_url": "https://console.example/callback"},
		{"app_id": 1, "slug": "angelbase", "client_id": "id", "client_secret": "secret", "private_key": "not a key", "webhook_secret": "0123456789abcdef", "redirect_url": "https://console.example/callback"},
		{"app_id": 1, "slug": "angelbase", "client_id": "id", "client_secret": "secret", "private_key": pemKey, "webhook_secret": "short", "redirect_url": "https://console.example/callback"},
		{"app_id": 1, "slug": "angelbase", "client_id": "id", "client_secret": "secret", "private_key": pemKey, "webhook_secret": "0123456789abcdef", "redirect_url": "http://console.example/callback"},
		{"app_id": 1, "slug": "angelbase", "client_id": "id", "client_secret": "secret", "private_key": pemKey, "webhook_secret": "0123456789abcdef", "redirect_url": "https://console.example/callback?x=1"},
	}
	for _, value := range invalid {
		if _, err := create(t, app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": value}); err == nil {
			t.Fatalf("accepted invalid GitHub config: %+v", value)
		}
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": githubAppKey, "scope": "runner:abc", "value": valid}); err == nil {
		t.Fatal("accepted a runner-scoped GitHub config")
	}
	before, _ := CurrentRevision(app)
	record := mustCreate(t, app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": valid})
	conf, err := githubApp(app)
	if err != nil || conf.AppID != 12345 || conf.Slug != "angelbase" || conf.RedirectURL != "https://console.example/app/github/callback" {
		t.Fatalf("config = %+v, %v", conf, err)
	}
	after, _ := CurrentRevision(app)
	if after != before {
		t.Fatal("backend-only GitHub settings changed the runner revision")
	}
	if runnerConfigKey(githubAppKey) {
		t.Fatal("github.app reaches runner config")
	}
	record.Set("value", map[string]any{"app_id": 12345, "slug": "angelbase", "client_id": "new-id", "client_secret": "new-secret", "private_key": pemKey, "webhook_secret": "0123456789abcdef", "redirect_url": "https://console.example/app/github/callback"})
	if err := app.Save(record); err != nil {
		t.Fatal(err)
	}
	conf, err = githubApp(app)
	if err != nil || conf.ClientID != "new-id" || conf.ClientSecret != "new-secret" {
		t.Fatal("config updates require a restart")
	}
}

func TestGitHubAppConfigStaysOutOfRunnerSnapshot(t *testing.T) {
	app := newApp(t)
	pemKey := githubTestKey(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "client-secret-canary",
		"private_key": pemKey, "webhook_secret": "0123456789abcdef",
		"redirect_url": "https://console.example/app/github/callback",
	}})
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 4, "memory_overcommit": 1})
	mustCreate(t, app, "pool_join_tokens", map[string]any{"pool": pool.Id, "token_hash": HashToken("join-me")})
	runner, err := enrollRunner(context.Background(), app, api.RegisterRequest{
		Token: "join-me", Name: "vm1", MachineArch: "aarch64", OSVersion: 1501000,
		CPUCount: 2, MemoryBytes: 4294967296, PrivateAddress: "192.168.64.10",
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotRecords(app, runner.RunnerID)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := snap.Config[githubAppKey]; leaked {
		t.Fatal("GitHub App private key or secrets leaked into runner config")
	}
}

func TestGitHubConnectionOAuthSealingActivityAndRefresh(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login/oauth/access_token":
			if err := r.ParseForm(); err != nil {
				t.Error(err)
				return
			}
			if r.Form.Get("grant_type") == "refresh_token" {
				if r.Form.Get("refresh_token") != "ghr_canary" {
					t.Errorf("refresh token = %q", r.Form.Get("refresh_token"))
				}
				io.WriteString(w, `{"access_token":"ghu_refreshed","refresh_token":"ghr_rotated","expires_in":28800,"refresh_token_expires_in":15897600}`)
				return
			}
			if r.Form.Get("code") != "auth-code-canary" {
				t.Errorf("code = %q", r.Form.Get("code"))
			}
			if r.Form.Get("code_verifier") == "" {
				t.Error("missing PKCE verifier")
			}
			io.WriteString(w, `{"access_token":"ghu_canary","refresh_token":"ghr_canary","expires_in":28800,"refresh_token_expires_in":15897600}`)
		case "/user":
			if r.Header.Get("Authorization") != "Bearer ghu_canary" {
				t.Errorf("authorization = %q", r.Header.Get("Authorization"))
			}
			io.WriteString(w, `{"id":42,"login":"octocat","type":"User","avatar_url":"https://avatars.example/u/42"}`)
		case "/user/installations":
			if r.Header.Get("Authorization") != "Bearer ghu_canary" {
				t.Errorf("installations authorization = %q", r.Header.Get("Authorization"))
			}
			io.WriteString(w, `{"total_count":0,"installations":[]}`)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	previousAPI, previousWeb := github.APIBase, github.WebBase
	github.APIBase, github.WebBase = server.URL, server.URL
	t.Cleanup(func() { github.APIBase, github.WebBase = previousAPI, previousWeb })

	f := newScheduleFixture(t)
	pemKey := githubTestKey(t)
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": pemKey, "webhook_secret": "0123456789abcdef",
		"redirect_url": "https://console.example/app/github/callback",
	}})
	token := userToken(t, f.app, "erin")
	raw := activityCall(t, f.app, token, "POST", "/api/namespaces/"+f.ns.Id+"/github/connections", "", 200)
	var start struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(raw, &start); err != nil || start.URL == "" {
		t.Fatalf("start response: %s", raw)
	}
	u, err := url.Parse(start.URL)
	if err != nil {
		t.Fatal(err)
	}
	query := u.Query()
	state, challenge := query.Get("state"), query.Get("code_challenge")
	if state == "" || challenge == "" || query.Get("client_id") != "id" || query.Get("allow_signup") != "false" {
		t.Fatalf("authorize URL = %s", start.URL)
	}
	if query.Get("redirect_uri") != "https://console.example/app/github/callback" {
		t.Errorf("redirect_uri = %q", query.Get("redirect_uri"))
	}

	if _, err := newUser(t, f.app, "bob"); err != nil {
		t.Fatal(err)
	}
	bobToken := userToken(t, f.app, "bob")
	body := `{"code":"auth-code-canary","state":"` + state + `"}`
	activityCall(t, f.app, bobToken, "POST", "/api/github/connections/complete", body, 400)
	raw = activityCall(t, f.app, token, "POST", "/api/github/connections/complete", body, 200)
	if strings.Contains(string(raw), "ghu_canary") || strings.Contains(string(raw), "sealed") {
		t.Fatal("credentials in completion response")
	}
	connection, err := f.app.FindFirstRecordByData("github_connections", "account_login", "octocat")
	if err != nil {
		t.Fatal(err)
	}
	if connection.GetString("access_token_sealed") == "" || strings.Contains(connection.GetString("access_token_sealed"), "ghu_canary") {
		t.Fatal("access token is not sealed")
	}
	if plain, err := sealedValue(f.app, connection, "access_token"); err != nil || plain != "ghu_canary" {
		t.Fatalf("access token = %q, %v", plain, err)
	}
	events, err := f.app.FindAllRecords("activity_events", dbx.HashExp{"action": "github.connection_connected"})
	if err != nil || len(events) != 1 || events[0].GetString("result") != "succeeded" {
		t.Fatalf("connect events = %d, %v", len(events), err)
	}

	raw = activityCall(t, f.app, token, "GET", "/api/namespaces/"+f.ns.Id+"/github/connections", "", 200)
	if strings.Contains(string(raw), "ghu_canary") || strings.Contains(string(raw), "sealed") {
		t.Fatal("connection list leaked credentials")
	}

	// An expired access token refreshes and rotates the refresh token.
	connection, _ = f.app.FindRecordById("github_connections", connection.Id)
	connection.Set("expires_at", types.NowDateTime().Add(-time.Minute))
	if err := f.app.Save(connection); err != nil {
		t.Fatal(err)
	}
	access, err := githubUserToken(context.Background(), f.app, connection)
	if err != nil || access != "ghu_refreshed" {
		t.Fatalf("refreshed token = %q, %v", access, err)
	}
	connection, _ = f.app.FindRecordById("github_connections", connection.Id)
	if plain, _ := sealedValue(f.app, connection, "refresh_token"); plain != "ghr_rotated" {
		t.Fatalf("rotated refresh token = %q", plain)
	}

	activityCall(t, f.app, token, "DELETE", "/api/namespaces/"+f.ns.Id+"/github/connections/"+connection.Id, "", 204)
	if _, err := f.app.FindRecordById("github_connections", connection.Id); err == nil {
		t.Fatal("connection survived deletion")
	}
	events, _ = f.app.FindAllRecords("activity_events", dbx.HashExp{"action": "github.connection_disconnected"})
	if len(events) != 1 || events[0].GetString("result") != "succeeded" {
		t.Fatalf("disconnect events = %d", len(events))
	}
}

func TestGitHubConnectionBelongsToNamespace(t *testing.T) {
	f := newScheduleFixture(t)
	connection := mustCreate(t, f.app, "github_connections", map[string]any{
		"namespace": f.ns.Id, "account_id": "42", "account_login": "octocat", "account_type": "User",
		"access_token": "ghu_user", "refresh_token": "ghr_user",
	})
	ns, err := f.app.FindRecordById("namespaces", f.ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("writers", []string{})
	ns.Set("readers", []string{})
	if err := f.app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if live := liveGitHubConnections(f.app, ns.Id); len(live) != 1 {
		t.Fatalf("connections after the author lost access = %d", len(live))
	}
	if view := githubConnectionView(connection); view["live"] != true {
		t.Fatalf("connection view = %+v", view)
	}
}

func TestGitHubServiceCreateUsesConnectionAndCachesToken(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/installations":
			io.WriteString(w, `{"total_count":1,"installations":[{"id":99,"account":{"login":"acme-org","type":"Organization","avatar_url":"https://avatars.example/org"}}]}`)
		case "/user/installations/99/repositories":
			io.WriteString(w, `{"total_count":1,"repositories":[{"id":456,"full_name":"acme-org/web","private":true,"default_branch":"main"}]}`)
		case "/app/installations/99/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_clone","expires_at":"`+expires+`"}`)
		case "/repositories/456":
			io.WriteString(w, `{"id":456,"full_name":"acme-org/web","private":true,"default_branch":"main"}`)
		case "/repos/acme-org/web/branches/v2", "/repos/acme-org/web/git/ref/tags/main":
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{}`)
		case "/repos/acme-org/web/git/ref/tags/v2", "/repos/acme-org/web/branches/main":
			io.WriteString(w, `{}`)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := github.APIBase
	github.APIBase = server.URL
	t.Cleanup(func() { github.APIBase = previous })

	f := newScheduleFixture(t)
	pemKey := githubTestKey(t)
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": pemKey, "webhook_secret": "0123456789abcdef",
		"redirect_url": "https://console.example/app/github/callback",
	}})
	mustCreate(t, f.app, "github_connections", map[string]any{
		"namespace": f.ns.Id, "account_id": "42", "account_login": "octocat", "account_type": "User",
		"access_token": "ghu_user", "refresh_token": "ghr_user",
	})
	existing, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{
		"namespace": f.ns.Id, "name": "web", "type": "web", "runtime": existing.GetString("runtime"),
		"tier": existing.GetString("tier"), "entrypoint": "./bin/web", "port": 3000,
		"git_provider": "github", "git_installation": "99", "git_repo_id": "456", "ref": "",
	})
	raw := activityCall(t, f.app, userToken(t, f.app, "erin"), "POST", "/api/collections/services/records", string(body), 200)
	if strings.Contains(string(raw), "ghs_clone") || strings.Contains(string(raw), "ghu_user") {
		t.Fatal("a GitHub token leaked into the service response")
	}
	service, err := f.app.FindFirstRecordByData("services", "name", "web")
	if err != nil {
		t.Fatal(err)
	}
	if service.GetString("git_provider") != "github" || service.GetString("git_repo") != "acme-org/web" ||
		service.GetString("git_default_branch") != "main" || service.GetString("git_secret") != "" {
		t.Fatalf("service = provider %q repo %q branch %q secret %q", service.GetString("git_provider"), service.GetString("git_repo"), service.GetString("git_default_branch"), service.GetString("git_secret"))
	}
	if repoURL, _ := sealedValue(f.app, service, "repo_url"); repoURL != "https://github.com/acme-org/web.git" {
		t.Fatalf("repo_url = %q", repoURL)
	}
	if token, ok := githubTokens.cachedClone(99, 456); !ok || token != "ghs_clone" {
		t.Fatalf("cached clone token = %q, %v", token, ok)
	}

	// A standalone service can switch from GitHub to Git and back. Each switch resets the
	// checkout and build cache, and the next deploy uses the new source.
	f.p.probeRepo = func(context.Context, string, api.GitProbe) (api.GitProbeResult, error) {
		return api.GitProbeResult{OK: true}, nil
	}
	token := userToken(t, f.app, "erin")
	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id,
		`{"git_provider":"git","git_installation":"","git_repo_id":"","repo_url":"https://git.example.com/new.git","git_secret":"","ref":"main"}`, 200)
	service, _ = f.app.FindRecordById("services", service.Id)
	if service.GetString("git_provider") != "git" || service.GetString("git_repo") != "" || service.GetString("git_installation") != "" ||
		service.GetString("git_repo_id") != "" || service.GetBool("auto_deploy") || service.GetInt("git_generation") != 1 || service.GetInt("build_cache_generation") != 1 {
		t.Fatalf("Git switch = %+v", service.PublicExport())
	}
	if repoURL, _ := sealedValue(f.app, service, "repo_url"); repoURL != "https://git.example.com/new.git" {
		t.Fatalf("Git repo_url = %q", repoURL)
	}

	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id,
		`{"git_provider":"github","git_installation":"99","git_repo_id":"456","ref":""}`, 200)
	service, _ = f.app.FindRecordById("services", service.Id)
	if service.GetString("git_provider") != "github" || service.GetString("git_repo") != "acme-org/web" ||
		!service.GetBool("auto_deploy") || service.GetInt("git_generation") != 2 || service.GetInt("build_cache_generation") != 2 {
		t.Fatalf("GitHub switch = %+v", service.PublicExport())
	}
	if repoURL, _ := sealedValue(f.app, service, "repo_url"); repoURL != "https://github.com/acme-org/web.git" {
		t.Fatalf("GitHub repo_url = %q", repoURL)
	}

	// Saving a ref records whether it is a branch or a tag, and a client can't forge it.
	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id, `{"ref":"v2"}`, 200)
	service, _ = f.app.FindRecordById("services", service.Id)
	if service.GetString("git_resolved_ref") != "refs/tags/v2" || githubRefKind(service) != "tag" {
		t.Fatalf("tag ref resolved to %q", service.GetString("git_resolved_ref"))
	}
	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id, `{"ref":"main"}`, 200)
	service, _ = f.app.FindRecordById("services", service.Id)
	if service.GetString("git_resolved_ref") != "refs/heads/main" {
		t.Fatalf("branch ref resolved to %q", service.GetString("git_resolved_ref"))
	}
	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id, `{"git_resolved_ref":"refs/tags/main"}`, 200)
	service, _ = f.app.FindRecordById("services", service.Id)
	if service.GetString("git_resolved_ref") != "refs/heads/main" {
		t.Fatalf("client set the resolved ref to %q", service.GetString("git_resolved_ref"))
	}

	// An in-progress deploy blocks a source switch.
	release := mustCreate(t, f.app, "releases", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "version": 1, "status": "building",
		"runner": f.runner.Id, "reason": "deploy",
	})
	mustCreate(t, f.app, "deployments", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "release": release.Id, "kind": "deploy", "status": "building",
	})
	activityCall(t, f.app, token, "PATCH", "/api/collections/services/records/"+service.Id,
		`{"git_provider":"git","repo_url":"https://git.example.com/new.git","ref":"main"}`, 400)
}

func TestGitHubRepositoryListingForNamespaceKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user/installations":
			io.WriteString(w, `{"total_count":1,"installations":[{"id":99,"account":{"login":"acme-org","type":"Organization","avatar_url":"https://avatars.example/org"}}]}`)
		case "/user/installations/99/repositories":
			io.WriteString(w, `{"total_count":1,"repositories":[{"id":456,"full_name":"acme-org/web","private":true,"default_branch":"main"}]}`)
		case "/repos/acme-org/web/branches":
			io.WriteString(w, `[{"name":"main"}]`)
		case "/repos/acme-org/web/tags":
			io.WriteString(w, `[{"name":"v1"}]`)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := github.APIBase
	github.APIBase = server.URL
	t.Cleanup(func() { github.APIBase = previous })

	f := newScheduleFixture(t)
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": githubTestKey(t), "webhook_secret": "0123456789abcdef",
		"redirect_url": "https://console.example/app/github/callback",
	}})
	mustCreate(t, f.app, "github_connections", map[string]any{
		"namespace": f.ns.Id, "account_id": "42", "account_login": "octocat", "account_type": "User",
		"access_token": "ghu_user", "refresh_token": "ghr_user",
	})
	session := userToken(t, f.app, "erin")
	writeKey := issueKey(t, f.app, session, f.ns.Id, levelWrite)
	readKey := issueKey(t, f.app, session, f.ns.Id, levelRead)

	raw := activityCall(t, f.app, writeKey.Token, "GET", "/api/namespaces/"+f.ns.Id+"/github/repositories", "", 200)
	if !strings.Contains(string(raw), `"full_name":"acme-org/web"`) || strings.Contains(string(raw), "ghu_user") {
		t.Fatalf("repositories = %s", raw)
	}
	raw = activityCall(t, f.app, writeKey.Token, "GET", "/api/namespaces/"+f.ns.Id+"/github/repositories/456/refs", "", 200)
	if !strings.Contains(string(raw), `"default_branch":"main"`) || !strings.Contains(string(raw), `"v1"`) {
		t.Fatalf("refs = %s", raw)
	}
	activityCall(t, f.app, readKey.Token, "GET", "/api/namespaces/"+f.ns.Id+"/github/repositories", "", 403)
}

func TestGitHubPushWebhookDeploysPinnedCommit(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app/installations/99/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_clone","expires_at":"`+expires+`"}`)
		case "/repos/acme-org/web/check-runs":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":1}`)
		case "/repos/acme-org/web/branches/main":
			io.WriteString(w, `{"name":"main"}`)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := github.APIBase
	github.APIBase = server.URL
	t.Cleanup(func() { github.APIBase = previous })

	f := newScheduleFixture(t)
	pemKey := githubTestKey(t)
	const secret = "0123456789abcdef"
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": pemKey, "webhook_secret": secret,
		"redirect_url": "https://console.example/app/github/callback",
	}})
	existing, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	version, err := f.app.FindFirstRecordByData("runtime_versions", "runtime", existing.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	version.Set("status", "ready")
	if err := f.app.Save(version); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, f.app, "services", map[string]any{
		"namespace": f.ns.Id, "name": "web", "type": "web", "runtime": existing.GetString("runtime"),
		"tier": existing.GetString("tier"), "entrypoint": "./bin/web", "port": 3000,
		"git_provider": "github", "git_installation": "99", "git_repo_id": "456",
		"git_repo": "acme-org/web", "git_default_branch": "main", "repo_url": "https://github.com/acme-org/web.git",
		"ref": "main", "auto_deploy": true,
	})
	commit := "0123456789abcdef0123456789abcdef01234567"
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"id":456,"full_name":"acme-org/web","default_branch":"main"},"installation":{"id":99}}`
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	signature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	scenario := &tests.ApiScenario{
		Name: "GitHub push", Method: "POST", URL: "/api/github/webhook", Body: strings.NewReader(body),
		Headers: map[string]string{
			"Content-Type": "application/json", "X-GitHub-Event": "push",
			"X-GitHub-Delivery": "delivery-1", "X-Hub-Signature-256": signature,
		},
		ExpectedStatus: 202, ExpectedContent: []string{"services"},
		TestAppFactory: func(testing.TB) *tests.TestApp { return f.app }, DisableTestAppCleanup: true,
	}
	scenario.Test(t)
	f.p.processGitHubDeliveries(context.Background())
	delivery, err := f.app.FindFirstRecordByData("github_deliveries", "delivery_id", "delivery-1")
	if err != nil {
		t.Fatal(err)
	}
	if delivery.GetString("outcome") != "deployed" || delivery.GetString("service") == "" || delivery.GetString("commit") != commit {
		t.Fatalf("delivery = %+v", delivery.PublicExport())
	}
	deployment, err := f.app.FindRecordById("deployments", delivery.GetString("deployment"))
	if err != nil {
		t.Fatal(err)
	}
	if deployment.GetString("service") != delivery.GetString("service") {
		t.Fatalf("deployment service = %q", deployment.GetString("service"))
	}
	release, err := f.app.FindRecordById("releases", deployment.GetString("release"))
	if err != nil || !release.GetBool("pinned") || release.GetString("ref") != commit {
		t.Fatalf("release = %+v, %v", release, err)
	}
}

func TestGitHubCheckRunLifecycle(t *testing.T) {
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	var created, updated map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/app/installations/99/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_checks","expires_at":"`+expires+`"}`)
		case r.URL.Path == "/repos/acme-org/web/check-runs" && r.Method == http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":77}`)
		case r.URL.Path == "/repos/acme-org/web/check-runs/77" && r.Method == http.MethodPatch:
			_ = json.NewDecoder(r.Body).Decode(&updated)
			io.WriteString(w, `{"id":77}`)
		case strings.HasPrefix(r.URL.Path, "/repos/acme-org/web/commits/") && strings.HasSuffix(r.URL.Path, "/check-runs") && r.Method == http.MethodGet:
			io.WriteString(w, `{"total_count":0,"check_runs":[]}`)
		default:
			t.Errorf("unexpected GitHub path %s %s", r.Method, r.URL.Path)
		}
	}))
	defer server.Close()
	previous := github.APIBase
	github.APIBase = server.URL
	t.Cleanup(func() { github.APIBase = previous })

	f := newScheduleFixture(t)
	pemKey := githubTestKey(t)
	mustCreate(t, f.app, "platform_config", map[string]any{"key": githubAppKey, "scope": "global", "value": map[string]any{
		"app_id": 12345, "slug": "angelbase", "client_id": "id", "client_secret": "secret",
		"private_key": pemKey, "webhook_secret": "0123456789abcdef",
		"redirect_url": "https://console.example/app/github/callback",
	}})
	existing, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	service := mustCreate(t, f.app, "services", map[string]any{
		"namespace": f.ns.Id, "name": "checks", "type": "web", "runtime": existing.GetString("runtime"),
		"tier": existing.GetString("tier"), "entrypoint": "./bin/checks", "port": 3000,
		"git_provider": "github", "git_installation": "99", "git_repo_id": "456",
		"git_repo": "acme-org/web", "git_default_branch": "main", "repo_url": "https://github.com/acme-org/web.git",
		"ref": "main", "auto_deploy": true,
	})
	commit := "89abcdef0123456789abcdef0123456789abcdef"
	release := mustCreate(t, f.app, "releases", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "version": 1, "status": "building",
		"runner": f.runner.Id, "commit_sha": commit, "pinned": true, "ref": commit,
		"reason": "deploy", "dataset": "keep",
	})
	deployment := mustCreate(t, f.app, "deployments", map[string]any{
		"service": service.Id, "namespace": f.ns.Id, "release": release.Id,
		"kind": "deploy", "status": "checking_out",
	})
	f.p.reconcileGitHubCheck(context.Background(), deployment.Id)
	deployment, _ = f.app.FindRecordById("deployments", deployment.Id)
	if deployment.GetString("github_check_run_id") != "77" || deployment.GetString("github_check_state") != "in_progress" {
		t.Fatalf("check state = %+v", deployment.PublicExport())
	}
	if created["status"] != "in_progress" || created["external_id"] != deployment.Id || created["head_sha"] != commit {
		t.Fatalf("create body = %+v", created)
	}
	deployment.Set("status", "succeeded")
	if err := f.app.Save(deployment); err != nil {
		t.Fatal(err)
	}
	f.p.reconcileGitHubCheck(context.Background(), deployment.Id)
	deployment, _ = f.app.FindRecordById("deployments", deployment.Id)
	if deployment.GetString("github_check_state") != "success" {
		t.Fatalf("updated state = %q", deployment.GetString("github_check_state"))
	}
	if updated["status"] != "completed" || updated["conclusion"] != "success" {
		t.Fatalf("update body = %+v", updated)
	}

	// Deleting the service cancels a check that is still in progress, rather than leaving it
	// in progress on GitHub after its deployment is gone.
	if _, err := f.app.DB().NewQuery("UPDATE deployments SET status = 'building', github_check_state = 'in_progress' WHERE id = {:id}").
		Bind(dbx.Params{"id": deployment.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	updated = nil
	if err := f.app.Delete(service); err != nil {
		t.Fatalf("delete service: %v", err)
	}
	f.p.githubBackground.Wait()
	if updated == nil || updated["status"] != "completed" || updated["conclusion"] != "cancelled" {
		t.Fatalf("cancel body = %+v", updated)
	}
	cancelledOutput, _ := updated["output"].(map[string]any)
	if cancelledOutput["title"] != "Service deleted" {
		t.Fatalf("cancel output = %+v", cancelledOutput)
	}
}

const githubWebhookSecret = "0123456789abcdef"

func githubWebhookSetup(t *testing.T, ref string) (scheduleFixture, *core.Record) {
	t.Helper()
	return githubWebhookSetupRefs(t, ref, []string{"main", "develop"}, []string{"v1.0.0"})
}

// githubWebhookSetupRefs is githubWebhookSetup with the branches and tags the fake GitHub
// repository has, for resolving a service's ref.
func githubWebhookSetupRefs(t *testing.T, ref string, branches, tags []string) (scheduleFixture, *core.Record) {
	t.Helper()
	expires := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/repos/acme-org/web/branches/"):
			if !slices.Contains(branches, strings.TrimPrefix(r.URL.Path, "/repos/acme-org/web/branches/")) {
				w.WriteHeader(http.StatusNotFound)
			}
			io.WriteString(w, `{}`)
		case strings.HasPrefix(r.URL.Path, "/repos/acme-org/web/git/ref/tags/"):
			if !slices.Contains(tags, strings.TrimPrefix(r.URL.Path, "/repos/acme-org/web/git/ref/tags/")) {
				w.WriteHeader(http.StatusNotFound)
			}
			io.WriteString(w, `{}`)
		case r.URL.Path == "/app/installations/99/access_tokens":
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"token":"ghs_clone","expires_at":"`+expires+`"}`)
		case strings.Contains(r.URL.Path, "/check-runs") && r.Method == http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":55}`)
		case strings.Contains(r.URL.Path, "/check-runs"):
			io.WriteString(w, `{"id":55}`)
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
		}
	}))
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
	existing, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	version, err := f.app.FindFirstRecordByData("runtime_versions", "runtime", existing.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	version.Set("status", "ready")
	if err := f.app.Save(version); err != nil {
		t.Fatal(err)
	}
	svc := mustCreate(t, f.app, "services", map[string]any{
		"namespace": f.ns.Id, "name": "web", "type": "web", "runtime": existing.GetString("runtime"),
		"tier": existing.GetString("tier"), "entrypoint": "./bin/web", "port": 3000,
		"git_provider": "github", "git_installation": "99", "git_repo_id": "456",
		"git_repo": "acme-org/web", "git_default_branch": "main", "repo_url": "https://github.com/acme-org/web.git",
		"ref": ref, "auto_deploy": true,
	})
	return f, svc
}

func postGitHubWebhook(t *testing.T, f scheduleFixture, event, delivery, body, signingSecret string, expected int, content ...string) {
	t.Helper()
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write([]byte(body))
	scenario := &tests.ApiScenario{
		Name: "GitHub webhook " + event, Method: "POST", URL: "/api/github/webhook", Body: strings.NewReader(body),
		Headers: map[string]string{
			"Content-Type": "application/json", "X-GitHub-Event": event,
			"X-GitHub-Delivery": delivery, "X-Hub-Signature-256": "sha256=" + hex.EncodeToString(mac.Sum(nil)),
		},
		ExpectedStatus:        expected,
		ExpectedContent:       content,
		TestAppFactory:        func(testing.TB) *tests.TestApp { return f.app },
		DisableTestAppCleanup: true,
	}
	scenario.Test(t)
}

func pushBody(ref, after string) string {
	return `{"ref":"` + ref + `","after":"` + after + `","repository":{"id":456,"full_name":"acme-org/web","default_branch":"main"},"installation":{"id":99}}`
}

func deliveryByID(t *testing.T, f scheduleFixture, delivery string) *core.Record {
	t.Helper()
	rows, err := f.app.FindAllRecords("github_deliveries", dbx.HashExp{"delivery_id": delivery})
	if err != nil || len(rows) != 1 {
		t.Fatalf("deliveries for %s: %d %v", delivery, len(rows), err)
	}
	return rows[0]
}

func TestGitHubWebhookBadSignatureRecordsNothing(t *testing.T) {
	f, _ := githubWebhookSetup(t, "main")
	commit := "0123456789abcdef0123456789abcdef01234567"
	postGitHubWebhook(t, f, "push", "bad-sig-1", pushBody("refs/heads/main", commit), "wrong-secret-wrong-secret", 401, "Unauthorized")
	rows, _ := f.app.FindAllRecords("github_deliveries")
	if len(rows) != 0 {
		t.Fatalf("bad signature recorded %d deliveries", len(rows))
	}
}

func TestGitHubWebhookDuplicateDeliveryIgnored(t *testing.T) {
	f, svc := githubWebhookSetup(t, "main")
	_ = svc
	commit := "0123456789abcdef0123456789abcdef01234567"
	postGitHubWebhook(t, f, "push", "dup-1", pushBody("refs/heads/main", commit), githubWebhookSecret, 202, "services")
	postGitHubWebhook(t, f, "push", "dup-1", pushBody("refs/heads/main", commit), githubWebhookSecret, 200, "ignored")
	rows, _ := f.app.FindAllRecords("github_deliveries", dbx.HashExp{"delivery_id": "dup-1"})
	if len(rows) != 1 {
		t.Fatalf("duplicate delivery rows = %d", len(rows))
	}
}

func TestGitHubWebhookReplayOfSupersededCommitIgnored(t *testing.T) {
	f, svc := githubWebhookSetup(t, "main")
	commitA := "0123456789abcdef0123456789abcdef01234567"
	commitB := "89abcdef0123456789abcdef0123456789abcdef"

	postGitHubWebhook(t, f, "push", "first-a", pushBody("refs/heads/main", commitA), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	if got := deliveryByID(t, f, "first-a"); got.GetString("outcome") != "deployed" {
		t.Fatalf("first delivery outcome = %q (%s)", got.GetString("outcome"), got.GetString("message"))
	}
	postGitHubWebhook(t, f, "push", "first-b", pushBody("refs/heads/main", commitB), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	second := deliveryByID(t, f, "first-b")
	if second.GetString("outcome") != "deployed" {
		t.Fatalf("second delivery outcome = %q (%s)", second.GetString("outcome"), second.GetString("message"))
	}
	// The runner never reports back in tests, so activate B's release by hand: a replay
	// is only a rollback once a different commit is the running one.
	deploymentB, err := f.app.FindRecordById("deployments", second.GetString("deployment"))
	if err != nil {
		t.Fatal(err)
	}
	svc, _ = f.app.FindRecordById("services", svc.Id)
	svc.Set("release", deploymentB.GetString("release"))
	if err := f.app.SaveNoValidate(svc); err != nil {
		t.Fatal(err)
	}
	currentRelease := svc.GetString("release")

	// Replay the captured commit-A payload under a fresh delivery ID.
	postGitHubWebhook(t, f, "push", "replay-a", pushBody("refs/heads/main", commitA), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	replay := deliveryByID(t, f, "replay-a")
	if replay.GetString("outcome") != "ignored" || !strings.Contains(replay.GetString("message"), "superseded") {
		t.Fatalf("replay outcome = %q (%s)", replay.GetString("outcome"), replay.GetString("message"))
	}
	svc, _ = f.app.FindRecordById("services", svc.Id)
	if svc.GetString("release") != currentRelease {
		t.Fatal("replay rolled the service back")
	}
}

func TestGitHubPendingDeliveryIgnoredAfterSourceRefChange(t *testing.T) {
	f, svc := githubWebhookSetup(t, "main")
	commit := "0123456789abcdef0123456789abcdef01234567"
	postGitHubWebhook(t, f, "push", "pending-1", pushBody("refs/heads/main", commit), githubWebhookSecret, 202, "services")

	svc.Set("ref", "develop")
	if err := f.app.SaveNoValidate(svc); err != nil {
		t.Fatal(err)
	}
	f.p.processGitHubDeliveries(context.Background())
	row := deliveryByID(t, f, "pending-1")
	if row.GetString("outcome") != "ignored" || !strings.Contains(row.GetString("message"), "source changed") {
		t.Fatalf("outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
}

func TestGitHubTagPushDeploys(t *testing.T) {
	f, _ := githubWebhookSetup(t, "v1.0.0")
	commit := "0123456789abcdef0123456789abcdef01234567"
	postGitHubWebhook(t, f, "push", "tag-1", pushBody("refs/tags/v1.0.0", commit), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	row := deliveryByID(t, f, "tag-1")
	if row.GetString("outcome") != "deployed" {
		t.Fatalf("tag delivery outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
}

func TestGitHubAuthorizationRevokedWebhookClearsConnections(t *testing.T) {
	f, _ := githubWebhookSetup(t, "main")
	connection := mustCreate(t, f.app, "github_connections", map[string]any{
		"namespace": f.ns.Id, "account_id": "777", "account_login": "octocat", "account_type": "User",
		"access_token": "ghu_canary", "refresh_token": "ghr_canary",
	})
	body := `{"action":"revoked","sender":{"id":777,"login":"octocat"}}`
	postGitHubWebhook(t, f, "github_app_authorization", "revoke-1", body, githubWebhookSecret, 200, "ok")
	connection, _ = f.app.FindRecordById("github_connections", connection.Id)
	if connection.GetDateTime("revoked_at").IsZero() {
		t.Fatal("connection was not marked revoked")
	}
	if plain, err := sealedValue(f.app, connection, "access_token"); err != nil || plain != "" {
		t.Fatalf("access token after revoke = %q, %v", plain, err)
	}
	if plain, err := sealedValue(f.app, connection, "refresh_token"); err != nil || plain != "" {
		t.Fatalf("refresh token after revoke = %q, %v", plain, err)
	}
}

func TestGitHubRepositoryRenameSyncsServices(t *testing.T) {
	f, svc := githubWebhookSetup(t, "main")
	body := `{"action":"renamed","repository":{"id":456,"full_name":"acme-org/web-renamed","default_branch":"main"},"installation":{"id":99}}`
	postGitHubWebhook(t, f, "repository", "rename-1", body, githubWebhookSecret, 200, "ok")
	svc, _ = f.app.FindRecordById("services", svc.Id)
	if svc.GetString("git_repo") != "acme-org/web-renamed" {
		t.Fatalf("git_repo = %q", svc.GetString("git_repo"))
	}
	if repoURL, _ := sealedValue(f.app, svc, "repo_url"); repoURL != "https://github.com/acme-org/web-renamed.git" {
		t.Fatalf("repo_url = %q", repoURL)
	}
}
