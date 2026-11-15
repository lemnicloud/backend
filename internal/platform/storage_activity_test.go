package platform

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

func TestStorageActivityAuthenticationAttributionReplayAndDeletedResources(t *testing.T) {
	app, ns, _, volume, secret := directStorageFixture(t)
	edge := kproxyEdge(t, app)
	p := &Platform{app: app}
	record := storageActivity{RequestID: strings.Repeat("a", 32), NamespaceID: ns.Id, VolumeID: volume.Id, AccessKeyID: secret.GetString("access_key_id"), Action: "s3.object_written", Key: "notes.txt", AcceptedUnixMs: time.Now().UnixMilli()}
	call := func(token string, in any) error {
		raw, _ := json.Marshal(in)
		r := httptest.NewRequest("POST", "/internal/storage/activity", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", token)
		r.Header.Set("X-Edge-Id", edge.Id)
		e := &core.RequestEvent{App: app, Event: router.Event{Request: r, Response: httptest.NewRecorder()}}
		return p.ingestStorageActivity(e)
	}
	if call("Bearer invalid", record) == nil {
		t.Fatal("unauthenticated event accepted")
	}
	token := "Bearer " + strings.Repeat("test-token-", 4)
	for i := 0; i < 2; i++ {
		if err := call(token, record); err != nil {
			t.Fatal(err)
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
	if call(token, forged) == nil {
		t.Fatal("cross-namespace activity accepted")
	}
	raw := map[string]any{"request_id": record.RequestID, "authorization": "signature-canary"}
	if call(token, raw) == nil {
		t.Fatal("unknown sensitive fields accepted")
	}
	if err := app.Delete(secret); err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(volume); err != nil {
		t.Fatal(err)
	}
	record.RequestID = strings.Repeat("c", 32)
	if err := call(token, record); err != nil {
		t.Fatal("queued activity lost deleted identity:", err)
	}
	rows, _ = app.FindAllRecords("activity_events")
	if len(rows) != 2 {
		t.Fatalf("unexpected event count: %d", len(rows))
	}
}
