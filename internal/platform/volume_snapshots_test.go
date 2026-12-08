package platform

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestVolumeSnapshotsLifecycle(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", 1e12)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	volume := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "pool": runner.GetString("pool"), "name": "data", "size_mb": 64, "status": "ready"})
	// Creation always begins pending; simulate the assigned runner's acknowledgement.
	if err = applyVolumeStatus(context.Background(), app, volume, api.VolumeStatus{Status: "ready", UsedBytes: 4096, LiveUsedBytes: 4096}); err != nil {
		t.Fatal(err)
	}
	viewer, _ := newUser(t, app, "snapviewer")
	_, _ = newUser(t, app, "snapstranger")
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": ns.Id, "user": viewer.Id, "role": "viewer"})
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	request := func(method, path, auth, body string) (int, []byte) {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", auth)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, b
	}
	base := "/api/volumes/" + volume.Id + "/snapshots"
	if code, _ := request("POST", base, token, `{}`); code != 503 {
		t.Fatalf("old/offline runner accepted: %d", code)
	}
	sess := p.runnerRPC().broker.replace(runner.Id, func() {}, runnerv1.Capability_CAPABILITY_VOLUME_SNAPSHOTS)
	defer p.runnerSrv.broker.end(sess)
	for _, auth := range []string{userToken(t, app, "snapviewer"), userToken(t, app, "snapstranger")} {
		if code, _ := request("POST", base, auth, `{}`); code != 404 {
			t.Fatalf("unauthorized create: %d", code)
		}
	}
	code, b := request("POST", base, token, `{"name":"Before deploy"}`)
	if code != 202 {
		t.Fatalf("create: %d %s", code, b)
	}
	var createdSnapshot struct {
		ID string `json:"id"`
	}
	if err = json.Unmarshal(b, &createdSnapshot); err != nil || createdSnapshot.ID == "" {
		t.Fatal(err, string(b))
	}
	if code, b = request("GET", base, userToken(t, app, "snapviewer"), ""); code != 200 || !strings.Contains(string(b), "Before deploy") {
		t.Fatalf("viewer list: %d %s", code, b)
	}
	if code, _ = request("POST", base+"/"+createdSnapshot.ID+"/restore", token, `{"name":"restored","size_mb":64}`); code != 400 {
		t.Fatalf("restored unready snapshot: %d", code)
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": storageDiskPriceKey, "scope": "global", "value": 100})
	state := api.VolumeStatus{Status: "ready", UsedBytes: 12288, LiveUsedBytes: 8192, SnapshotUsedBytes: 4096, Snapshots: []api.VolumeSnapshotStatus{{ID: createdSnapshot.ID, Status: "ready", ReferencedBytes: 8192, UniqueBytes: 4096}}}
	if err = applyVolumeStatus(context.Background(), app, volume, state); err != nil {
		t.Fatal(err)
	}
	usage, err := namespaceUsage(app, ns.Id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if usage.StorageMB != 64 || usage.VolumeUsedBytes != 12288 || usage.VolumeSnapshotUsedBytes != 4096 || usage.StorageCreditsPerHour != 100 {
		t.Fatalf("snapshot usage double-counted: %+v", usage)
	}
	s, _ := app.FindRecordById("volume_snapshots", createdSnapshot.ID)
	if !s.GetBool("captured") {
		t.Fatal("successful capture not persisted")
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range snap.Volumes {
		if v.ID == volume.Id {
			found = len(v.Snapshots) == 1 && v.Snapshots[0].Status == "ready"
		}
	}
	if !found {
		t.Fatal("snapshot desired state missing")
	}
	if code, _ = request("DELETE", "/api/collections/volumes/records/"+volume.Id, token, ""); code != 400 {
		t.Fatalf("deleted source with snapshot: %d", code)
	}
	ns.Set("limit_storage_mb", 64)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if code, _ = request("POST", base+"/"+createdSnapshot.ID+"/restore", token, `{"name":"restored","size_mb":64}`); code == 202 {
		t.Fatal("restore bypassed namespace allocation limit")
	}
	ns.Set("limit_storage_mb", 128)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	code, b = request("POST", base+"/"+createdSnapshot.ID+"/restore", token, `{"name":"restored","size_mb":64}`)
	if code != 202 {
		t.Fatalf("restore: %d %s", code, b)
	}
	var restored struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(b, &restored)
	dest, err := app.FindRecordById("volumes", restored.ID)
	if err != nil {
		t.Fatal(err)
	}
	if dest.GetString("runner") != runner.Id || dest.GetString("restore_snapshot") != createdSnapshot.ID || dest.GetString("service") != "" {
		t.Fatalf("restore assignment: %s", b)
	}
	if code, _ = request("DELETE", base+"/"+createdSnapshot.ID, token, ""); code != 400 {
		t.Fatalf("deleted restore source while pending: %d", code)
	}
	if err = applyVolumeStatus(context.Background(), app, dest, api.VolumeStatus{Status: "ready", UsedBytes: 8192, LiveUsedBytes: 8192}); err != nil {
		t.Fatal(err)
	}
	if code, b = request("DELETE", base+"/"+createdSnapshot.ID, token, ""); code != 202 {
		t.Fatalf("delete: %d %s", code, b)
	}
	if code, _ = request("POST", base+"/"+createdSnapshot.ID+"/restore", token, `{"name":"another","size_mb":64}`); code != 400 {
		t.Fatalf("restored deleting snapshot: %d", code)
	}
	state.Snapshots = []api.VolumeSnapshotStatus{{ID: createdSnapshot.ID, Status: "destroyed"}}
	state.SnapshotUsedBytes = 0
	state.UsedBytes = 8192
	if err = applyVolumeStatus(context.Background(), app, volume, state); err != nil {
		t.Fatal(err)
	}
	// A duplicate deletion report is harmless.
	if err = applyVolumeStatus(context.Background(), app, volume, state); err != nil {
		t.Fatal(err)
	}
	if _, err = app.FindRecordById("volume_snapshots", createdSnapshot.ID); err == nil {
		t.Fatal("snapshot record retained after destruction")
	}
	if _, err = app.FindRecordById("volumes", restored.ID); err != nil {
		t.Fatal("snapshot deletion removed independent restored volume")
	}

	if code, b = request("DELETE", "/api/collections/volumes/records/"+volume.Id, token, ""); code != 204 {
		t.Fatalf("source delete: %d %s", code, b)
	}
	usage, err = namespaceUsage(app, ns.Id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if usage.StorageMB != 128 {
		t.Fatal("deleting volume released allocation before physical destruction")
	}
	if _, err = create(t, app, "volumes", map[string]any{"namespace": ns.Id, "pool": runner.GetString("pool"), "name": "too-much", "size_mb": 1}); err == nil {
		t.Fatal("reused capacity before physical destruction")
	}
	if err = applyVolumeStatus(context.Background(), app, volume, api.VolumeStatus{Destroyed: true}); err != nil {
		t.Fatal(err)
	}
	usage, err = namespaceUsage(app, ns.Id, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if usage.StorageMB != 64 {
		t.Fatal("destroyed volume did not release allocation")
	}
}
