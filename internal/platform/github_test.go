package platform

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"testing"

	"angelcloud/backend/api"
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
