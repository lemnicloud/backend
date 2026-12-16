package platform

import (
	"fmt"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// The console's service templates choose a record's ID before creating it, so a create whose
// response was lost can be looked up afterwards. A repeat with the same ID must not make a
// second record.
func TestUsersChooseRecordIDs(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns := svc.GetString("namespace")
	namespace, err := app.FindRecordById("namespaces", ns)
	if err != nil {
		t.Fatal(err)
	}
	namespace.Set("credits", 10000000)
	if err := app.Save(namespace); err != nil {
		t.Fatal(err)
	}
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	pool := tierPool(app, tier)
	poolRecord, err := app.FindRecordById("runner_pools", pool)
	if err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "erin")
	for _, c := range []struct{ collection, id, body string }{
		{"networks", "tplnetwork00001", fmt.Sprintf(`{"id":"tplnetwork00001","namespace":%q,"name":"blog","ip_range":"10.10.0.0/16","region":%q}`, ns, poolRecord.GetString("region"))},
		{"services", "tplservice00001", fmt.Sprintf(`{"id":"tplservice00001","namespace":%q,"name":"blog","type":"web","runtime":%q,"tier":%q,"repo_url":"https://git.example.com/blog.git","entrypoint":"bun main.js","network":"tplnetwork00001","cell_count":1}`, ns, svc.GetString("runtime"), tier.Id)},
		{"volumes", "tplvolume000001", fmt.Sprintf(`{"id":"tplvolume000001","namespace":%q,"name":"blog-data","pool":%q,"size_mb":1024,"service":"tplservice00001","mount_path":"data"}`, ns, pool)},
	} {
		path := "/api/collections/" + c.collection + "/records"
		activityCall(t, app, token, "POST", path, c.body, 200)
		if _, err := app.FindRecordById(c.collection, c.id); err != nil {
			t.Fatalf("%s: the chosen ID wasn't kept: %v", c.collection, err)
		}
		activityCall(t, app, token, "POST", path, c.body, 400)
		if n, _ := app.CountRecords(c.collection); c.collection != "services" && n != 1 {
			t.Fatalf("%s: a repeated create left %d records", c.collection, n)
		}
	}
}
