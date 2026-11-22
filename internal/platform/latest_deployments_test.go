package platform

import (
	"encoding/json"
	"fmt"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
)

func TestLatestDeploymentsIsolationHistoryAndSource(t *testing.T) {
	app, svc, _ := domainFixture(t)
	ns := svc.GetString("namespace")
	token := userToken(t, app, "erin")
	busy := mustCreate(t, app, "services", map[string]any{"namespace": ns, "name": "busy", "type": "web", "repo_url": "https://git.example.com/busy.git", "runtime": svc.GetString("runtime"), "entrypoint": "./server", "tier": svc.GetString("tier"), "cell_count": 1})
	insert := func(id, service, kind, status, created string) {
		t.Helper()
		_, err := app.DB().Insert("deployments", dbx.Params{"id": id, "service": service, "namespace": ns, "kind": kind, "status": status, "created": created}).Execute()
		if err != nil {
			t.Fatal(err)
		}
	}
	insert("quietfailed0001", svc.Id, "deploy", "failed", "2026-01-01 00:00:00.000Z")
	for i := 0; i < 101; i++ {
		insert(fmt.Sprintf("busy%011d", i), busy.Id, "deploy", "succeeded", "2026-01-02 00:00:00.000Z")
	}
	insert("busyenvchange01", busy.Id, "env_change", "succeeded", "2026-01-03 00:00:00.000Z")
	before, _ := app.CountRecords("activity_events")
	path := "/api/namespaces/" + ns + "/latest-deployments"
	for _, source := range []bool{false, true} {
		raw := activityCall(t, app, token, "GET", fmt.Sprintf("%s?source_only=%t", path, source), "", 200)
		var rows []struct{ Service, Kind, Status string }
		if err := json.Unmarshal(raw, &rows); err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 {
			t.Fatalf("got %d latest rows: %s", len(rows), raw)
		}
		foundQuiet := false
		for _, r := range rows {
			if r.Service == svc.Id {
				foundQuiet = r.Status == "failed"
			}
			if r.Service == busy.Id && ((source && r.Kind != "deploy") || (!source && r.Kind != "env_change")) {
				t.Fatalf("wrong latest source: %s", raw)
			}
		}
		if !foundQuiet {
			t.Fatal("lost failure beyond latest 100")
		}
	}
	bob, err := newUser(t, app, "bob")
	if err != nil {
		t.Fatal(err)
	}
	bobToken := userToken(t, app, "bob")
	activityCall(t, app, bobToken, "GET", path, "", 404)
	bobNS, _ := app.FindFirstRecordByData("namespaces", "personal_for", bob.Id)
	raw := activityCall(t, app, bobToken, "GET", "/api/namespaces/"+bobNS.Id+"/latest-deployments", "", 200)
	if string(raw) != "[]" {
		t.Fatalf("empty namespace = %s", raw)
	}
	activityCall(t, app, "", "GET", path, "", 401)
	after, _ := app.CountRecords("activity_events")
	if before != after {
		t.Fatal("summary reads produced activity")
	}
}
