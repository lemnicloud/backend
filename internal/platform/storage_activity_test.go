package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func storageActivityMux(t *testing.T, app core.App) http.Handler {
	t.Helper()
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
	return mux
}

func TestStorageActivityAuthenticationAttributionReplayAndDeletedResources(t *testing.T) {
	app, ns, _, volume, secret := directStorageFixture(t)
	edge := kproxyEdge(t, app)
	mux := storageActivityMux(t, app)
	record := storageActivity{RequestID: strings.Repeat("a", 32), NamespaceID: ns.Id, VolumeID: volume.Id, AccessKeyID: secret.GetString("access_key_id"), Action: "s3.object_written", Key: "notes.txt", AcceptedUnixMs: time.Now().UnixMilli()}
	call := func(token string, in any) int {
		raw, _ := json.Marshal(in)
		r := httptest.NewRequest("POST", "/internal/storage/activity", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", token)
		r.Header.Set("X-Edge-Id", edge.Id)
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		return w.Code
	}
	if status := call("Bearer invalid", record); status != http.StatusUnauthorized {
		t.Fatalf("invalid token returned %d", status)
	}
	token := "Bearer " + strings.Repeat("test-token-", 4)
	for i := 0; i < 2; i++ {
		if status := call(token, record); status != http.StatusNoContent {
			t.Fatalf("valid activity returned %d", status)
		}
	}
	rows, err := app.FindAllRecords("activity_events")
	if err != nil || len(rows) != 1 {
		t.Fatalf("replayed activity: %d %v", len(rows), err)
	}
	event := rows[0]
	if event.GetString("namespace") != ns.Id || event.GetString("actor_id") != secret.Id || event.GetString("resource_id") != volume.Id || event.GetString("result") != "accepted" {
		t.Fatalf("incorrect attribution: %s", activityJSON(event))
	}
	if strings.Contains(activityJSON(event), "HIGH_ENTROPY_TEST_SECRET") || strings.Contains(activityJSON(event), record.AccessKeyID) {
		t.Fatal("credential leaked")
	}
	forged := record
	forged.RequestID = strings.Repeat("b", 32)
	stranger, _ := newUser(t, app, "storage-audit-stranger")
	otherNS := mustCreate(t, app, "namespaces", map[string]any{"name": "Other", "kind": "shared", "slug": "storage-other", "writers": []string{stranger.Id}})
	forged.NamespaceID = otherNS.Id
	if status := call(token, forged); status != http.StatusForbidden {
		t.Fatalf("cross-namespace activity returned %d", status)
	}
	raw := map[string]any{"request_id": record.RequestID, "authorization": "signature-canary"}
	if status := call(token, raw); status != http.StatusBadRequest {
		t.Fatalf("unknown sensitive fields returned %d", status)
	}
	if err := app.Delete(secret); err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(volume); err != nil {
		t.Fatal(err)
	}
	record.RequestID = strings.Repeat("c", 32)
	if status := call(token, record); status != http.StatusNoContent {
		t.Fatalf("queued activity for deleted resource returned %d", status)
	}
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 2 {
		t.Fatalf("unexpected event count: %d", len(rows))
	}
}
