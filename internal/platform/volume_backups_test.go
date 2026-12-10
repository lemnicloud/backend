package platform

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func configureBackupOAuth(t *testing.T, app core.App) *core.Record {
	t.Helper()
	return mustCreate(t, app, "platform_config", map[string]any{"key": googleBackupConfigKey, "scope": "global", "value": map[string]string{"client_id": "test-client", "client_secret": "client-secret-canary", "redirect_url": "https://console.example/app/google-drive/callback"}})
}

type backupRoundTripper struct {
	base   http.RoundTripper
	target *url.URL
}

func (b backupRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "oauth2.googleapis.com" && r.URL.Host != "www.googleapis.com" {
		return b.base.RoundTrip(r)
	}
	copy := r.Clone(r.Context())
	u := *r.URL
	u.Scheme = b.target.Scheme
	u.Host = b.target.Host
	copy.URL = &u
	return b.base.RoundTrip(copy)
}
func TestGoogleDriveConnectionOAuthIsolationSealingAndActivity(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/token" {
			io.WriteString(w, `{"access_token":"access-canary","refresh_token":"refresh-canary","token_type":"Bearer","expires_in":3600}`)
			return
		}
		if r.URL.Path == "/drive/v3/files" {
			var metadata struct {
				Name string `json:"name"`
			}
			if json.NewDecoder(r.Body).Decode(&metadata) != nil || metadata.Name != "angelbase exports" {
				t.Error("incorrect export folder name")
			}
			if r.Header.Get("Authorization") != "Bearer access-canary" {
				t.Error("missing provider authorization")
			}
			io.WriteString(w, `{"id":"backup-folder"}`)
			return
		}
		if r.URL.Path == "/drive/v3/about" {
			if r.Header.Get("Authorization") != "Bearer access-canary" {
				t.Error("missing profile authorization")
			}
			io.WriteString(w, `{"user":{"photoLink":"https://lh3.googleusercontent.com/avatar"}}`)
			return
		}
		t.Errorf("unexpected provider path %s", r.URL.Path)
	}))
	defer server.Close()
	endpoint, _ := url.Parse(server.URL)
	previous := http.DefaultTransport
	http.DefaultTransport = backupRoundTripper{base: previous, target: endpoint}
	defer func() { http.DefaultTransport = previous }()
	f := newScheduleFixture(t)
	configureBackupOAuth(t, f.app)
	token := userToken(t, f.app, "erin")
	start := func() (string, string) {
		raw := activityCall(t, f.app, token, "POST", "/api/namespaces/"+f.ns.Id+"/backup-connections/google-drive", `{"name":"My Drive"}`, 200)
		var body struct {
			URL string `json:"url"`
		}
		json.Unmarshal(raw, &body)
		u, _ := url.Parse(body.URL)
		return u.Query().Get("state"), u.Query().Get("code_challenge")
	}
	state, challenge := start()
	if state == "" || challenge == "" {
		t.Fatal("OAuth state or PKCE missing")
	}
	_, err := newUser(t, f.app, "bob")
	if err != nil {
		t.Fatal(err)
	}
	bobToken := userToken(t, f.app, "bob")
	body := `{"code":"auth-code-canary","state":"` + state + `"}`
	activityCall(t, f.app, bobToken, "POST", "/api/backup-connections/google-drive/complete", body, 400)
	raw := activityCall(t, f.app, token, "POST", "/api/backup-connections/google-drive/complete", body, 200)
	if strings.Contains(string(raw), "canary") {
		t.Fatal("credentials in API response")
	}
	var response struct {
		Connection struct {
			ID string `json:"id"`
		} `json:"connection"`
	}
	if json.Unmarshal(raw, &response) != nil || response.Connection.ID == "" {
		t.Fatalf("response: %s", raw)
	}
	connection, err := f.app.FindRecordById("backup_connections", response.Connection.ID)
	if err != nil {
		t.Fatal(err)
	}
	if connection.GetString("token_sealed") == "" || strings.Contains(connection.GetString("token_sealed"), "refresh-canary") {
		t.Fatal("refresh token is not sealed")
	}
	if plain, err := sealedValue(f.app, connection, "token"); err != nil || plain != "refresh-canary" {
		t.Fatalf("token could not be opened: %v", err)
	}
	if connection.GetString("avatar_url") != "https://lh3.googleusercontent.com/avatar" || !strings.Contains(string(raw), "lh3.googleusercontent.com/avatar") {
		t.Fatal("profile picture is missing from the connection")
	}
	activityCall(t, f.app, token, "POST", "/api/backup-connections/google-drive/complete", body, 400)
	raw = activityCall(t, f.app, token, "GET", "/api/namespaces/"+f.ns.Id+"/backup-connections", "", 200)
	if strings.Contains(string(raw), "canary") || strings.Contains(string(raw), "sealed") {
		t.Fatal("connection list leaked credentials")
	}
	if !strings.Contains(string(raw), "lh3.googleusercontent.com/avatar") {
		t.Fatal("profile picture is missing from the connection list")
	}
	connection.Set("avatar_url", "")
	if err := f.app.Save(connection); err != nil {
		t.Fatal(err)
	}
	backupAvatarAttempts.Lock()
	backupAvatarAttempts.at = map[string]time.Time{}
	backupAvatarAttempts.Unlock()
	raw = activityCall(t, f.app, token, "GET", "/api/namespaces/"+f.ns.Id+"/backup-connections", "", 200)
	if !strings.Contains(string(raw), "lh3.googleusercontent.com/avatar") {
		t.Fatal("profile picture was not backfilled")
	}
	activityCall(t, f.app, bobToken, "GET", "/api/namespaces/"+f.ns.Id+"/backup-connections", "", 404)
	activityCall(t, f.app, bobToken, "DELETE", "/api/namespaces/"+f.ns.Id+"/backup-connections/"+connection.Id, "", 404)
	activityCall(t, f.app, token, "GET", "/api/collections/backup_connections/records", "", 403)
	events, err := f.app.FindAllRecords("activity_events", dbx.HashExp{"action": "backup.connection_connected"})
	if err != nil || len(events) != 1 {
		t.Fatalf("connection events: %d %v", len(events), err)
	}
	for _, event := range events {
		payload, _ := json.Marshal(event.PublicExport())
		if strings.Contains(string(payload), "canary") || strings.Contains(string(payload), challenge) {
			t.Fatal("credentials in activity")
		}
	}
	activityCall(t, f.app, token, "DELETE", "/api/namespaces/"+f.ns.Id+"/backup-connections/"+connection.Id, "", 204)
	if _, err = f.app.FindRecordById("backup_connections", connection.Id); err == nil {
		t.Fatal("disconnect retained credential")
	}
}
func TestScheduledBackupLifecycleAndIsolation(t *testing.T) {
	f := newScheduleFixture(t)
	configureBackupOAuth(t, f.app)
	f.p.runnerRPC().broker.replace(f.runner.Id, func() {}, rv.Capability_CAPABILITY_VOLUME_SNAPSHOTS, rv.Capability_CAPABILITY_VOLUME_BACKUPS)
	conn := mustCreate(t, f.app, "backup_connections", map[string]any{"namespace": f.ns.Id, "name": "Drive", "provider": "google_drive", "folder_id": "folder", "token": "refresh-canary"})
	now := time.Now().UTC()
	job := f.job(t, "volume.export", now, 2)
	job.Set("config", map[string]any{"connection": conn.Id, "keep_last": 2})
	if err := f.app.Save(job); err != nil {
		t.Fatal(err)
	}
	oldRun, err := f.p.dispatchScheduledJob(job.Id, now, true)
	if err != nil || oldRun.GetString("status") != "skipped" || oldRun.GetString("result_id") != "" {
		t.Fatal("dispatched zstd export to an unsupported runner")
	}
	f.p.runnerRPC().broker.replace(f.runner.Id, func() {}, rv.Capability_CAPABILITY_VOLUME_SNAPSHOTS, rv.Capability_CAPABILITY_VOLUME_BACKUPS, rv.Capability_CAPABILITY_VOLUME_BACKUPS_ZSTD)
	run, err := f.p.dispatchScheduledJob(job.Id, now, true)
	if err != nil || run.GetString("status") != "running" {
		t.Fatalf("dispatch: %v %+v", err, run)
	}
	b, err := f.app.FindRecordById("volume_backups", run.GetString("result_id"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := f.app.FindRecordById("volume_snapshots", b.GetString("snapshot"))
	if err != nil || !snapshot.GetBool("temporary") {
		t.Fatal("missing temporary snapshot")
	}
	if !strings.HasSuffix(b.GetString("filename"), ".tar.zst") {
		t.Fatal("new backup filename is not tar.zst")
	}
	if err = queueVolumeSnapshotDeletion(f.app, snapshot); err == nil {
		t.Fatal("deleted snapshot during export")
	}
	token := userToken(t, f.app, "erin")
	raw := activityCall(t, f.app, token, "GET", "/api/volumes/"+f.volume.Id+"/snapshots", "", 200)
	if strings.Contains(string(raw), snapshot.Id) {
		t.Fatal("temporary snapshot shown as customer recovery point")
	}
	request, err := backupForSnapshot(f.app, snapshot)
	if err != nil || request.Destination.GoogleDrive.RefreshToken != "refresh-canary" {
		t.Fatalf("request: %v", err)
	}
	if err = applyVolumeSnapshotStatuses(f.app, f.volume, []api.VolumeSnapshotStatus{{ID: snapshot.Id, Status: "ready", Backup: &api.VolumeBackupStatus{Status: "succeeded", FileID: "file-id", Bytes: 42}}}); err != nil {
		t.Fatal(err)
	}
	snapshot, _ = f.app.FindRecordById("volume_snapshots", snapshot.Id)
	if snapshot.GetString("desired_state") != "deleted" {
		t.Fatal("completed backup retained temporary snapshot")
	}
	if err = f.p.pollScheduledRun(run.Id, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	run, _ = f.app.FindRecordById("scheduled_job_runs", run.Id)
	if run.GetString("status") != "succeeded" {
		t.Fatal(run.GetString("status"))
	}
	raw = activityCall(t, f.app, token, "GET", "/api/namespaces/"+f.ns.Id+"/scheduled-jobs/"+job.Id+"/runs", "", 200)
	if !strings.Contains(string(raw), "https://drive.google.com/file/d/file-id/view") || strings.Contains(string(raw), "refresh-canary") {
		t.Fatalf("invalid run history: %s", raw)
	}
	other, err := newUser(t, f.app, "other")
	if err != nil {
		t.Fatal(err)
	}
	otherNS, _ := f.app.FindFirstRecordByData("namespaces", "personal_for", other.Id)
	bad := *job
	bad.Set("namespace", otherNS.Id)
	if err = (backupJobHandler{p: f.p}).Validate(f.app, &bad); err == nil {
		t.Fatal("accepted cross-namespace connection")
	}
}

func TestBackupDisconnectActivityRollback(t *testing.T) {
	f := newScheduleFixture(t)
	conn := mustCreate(t, f.app, "backup_connections", map[string]any{"namespace": f.ns.Id, "name": "Drive", "provider": "google_drive", "folder_id": "folder", "token": "refresh-canary"})
	token := userToken(t, f.app, "erin")
	f.app.OnRecordCreate("activity_events").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("result") != "failed" {
			return errors.New("event write unavailable")
		}
		return e.Next()
	})
	activityCall(t, f.app, token, "DELETE", "/api/namespaces/"+f.ns.Id+"/backup-connections/"+conn.Id, "", 400)
	if _, err := f.app.FindRecordById("backup_connections", conn.Id); err != nil {
		t.Fatal("credential deletion survived failed activity write")
	}
	events, err := f.app.FindAllRecords("activity_events", dbx.HashExp{"action": "backup.connection_disconnected"})
	if err != nil || len(events) != 1 {
		t.Fatalf("failure events: %d %v", len(events), err)
	}
	event := events[0]
	if event.GetString("result") != "failed" || event.GetString("actor_kind") != "user" || event.GetString("namespace") != f.ns.Id || event.GetString("resource_name") != "Drive" || event.GetString("error_code") != "disconnect_failed" {
		t.Fatalf("invalid failure event: %+v", event.PublicExport())
	}
	raw, _ := json.Marshal(event.PublicExport())
	if strings.Contains(string(raw), "canary") || strings.Contains(string(raw), "unavailable") {
		t.Fatal("raw error or credential leaked into activity")
	}
}

func TestGoogleBackupPlatformConfig(t *testing.T) {
	f := newScheduleFixture(t)
	if _, err := googleBackupOAuth(f.app); err == nil {
		t.Fatal("missing config enabled connections")
	}
	for _, invalid := range []map[string]any{
		{"client_id": "id", "client_secret": "secret", "redirect_url": "http://console.example/callback"},
		{"client_id": "id", "redirect_url": "https://console.example/callback"},
		{"client_id": 123, "client_secret": "secret", "redirect_url": "https://console.example/callback"},
	} {
		if _, err := create(t, f.app, "platform_config", map[string]any{"key": googleBackupConfigKey, "scope": "global", "value": invalid}); err == nil {
			t.Fatal("accepted invalid OAuth config")
		}
	}
	before, _ := CurrentRevision(f.app)
	config := configureBackupOAuth(t, f.app)
	conf, err := googleBackupOAuth(f.app)
	if err != nil || conf.ClientID != "test-client" || conf.ClientSecret != "client-secret-canary" {
		t.Fatalf("config not loaded: %v", err)
	}
	config.Set("value", map[string]string{"client_id": "new-client", "client_secret": "new-secret", "redirect_url": "https://console.example/new-callback"})
	if err := f.app.Save(config); err != nil {
		t.Fatal(err)
	}
	conf, err = googleBackupOAuth(f.app)
	if err != nil || conf.ClientID != "new-client" || conf.RedirectURL != "https://console.example/new-callback" {
		t.Fatal("config updates require a restart")
	}
	after, _ := CurrentRevision(f.app)
	if after != before {
		t.Fatal("backend-only settings changed runner config revision")
	}
	cf := mustCreate(t, f.app, "platform_config", map[string]any{"key": cloudflareAPITokenKey, "scope": "global", "value": "cloudflare-token-canary"})
	for _, invalid := range []any{"", 123, map[string]any{"token": "x"}} {
		cf.Set("value", invalid)
		if err := f.app.Save(cf); err == nil {
			t.Fatal("accepted invalid Cloudflare token")
		}
	}
	cf.Set("value", "cloudflare-token-canary")
	cf.Set("scope", "runner:"+f.runner.Id)
	if err := f.app.Save(cf); err == nil {
		t.Fatal("accepted runner-scoped Cloudflare token")
	}
	snapshot, err := snapshotRecords(f.app, f.runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if _, leaked := snapshot.Config[cloudflareAPITokenKey]; leaked {
		t.Fatal("Cloudflare token leaked into runner config")
	}
	if _, leaked := snapshot.Config[googleBackupConfigKey]; leaked {
		t.Fatal("OAuth credentials leaked into general runner config")
	}
	config.Set("scope", "runner:"+f.runner.Id)
	if err := f.app.Save(config); err == nil {
		t.Fatal("accepted runner-scoped OAuth credentials")
	}
	activityCall(t, f.app, userToken(t, f.app, "erin"), "GET", "/api/collections/platform_config/records", "", 403)
}
