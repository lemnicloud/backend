package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

const pagesPath = "/api/collections/pages/records"

type pageJSON struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Volume       string `json:"volume"`
	SPA          bool   `json:"spa"`
	Enabled      bool   `json:"enabled"`
	Host         string `json:"host"`
	URL          string `json:"url"`
	RegionName   string `json:"region_name"`
	VolumeName   string `json:"volume_name"`
	Status       string `json:"status"`
	StatusReason string `json:"status_reason"`
}

// pagesFixture is a namespace with direct S3, a region with a pages domain, and a fresh runner
// the namespace's volumes (and its one service) use.
func pagesFixture(t *testing.T) (app *tests.TestApp, ns, region, runner, svc *core.Record) {
	t.Helper()
	app = newApp(t)
	svc, _, runner = deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	region = testRegion(t, app)
	region.Set("pages_domain", "pages.test")
	if err := app.Save(region); err != nil {
		t.Fatal(err)
	}
	setConfig(t, app, "storage.direct_namespaces", []string{ns.Id})
	return app, ns, region, runner, svc
}

func newPage(t *testing.T, app core.App, ns, region *core.Record, name, volume string) *core.Record {
	t.Helper()
	fields := map[string]any{"namespace": ns.Id, "name": name, "region": region.Id, "enabled": true}
	if volume != "" {
		fields["volume"] = volume
	}
	page := mustCreate(t, app, "pages", fields)
	page, err := app.FindRecordById("pages", page.Id)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

// setPageVolume writes the relation without the request hooks, to build the states the status
// checks defend against.
func setPageVolume(t *testing.T, app core.App, page *core.Record, volume string) *core.Record {
	t.Helper()
	if _, err := app.DB().NewQuery("UPDATE pages SET volume={:v} WHERE id={:id}").Bind(dbx.Params{"v": volume, "id": page.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	page, err := app.FindRecordById("pages", page.Id)
	if err != nil {
		t.Fatal(err)
	}
	return page
}

func TestPagesAPI(t *testing.T) {
	app, ns, region, runner, svc := pagesFixture(t)
	token := userToken(t, app, "erin")
	create := func(body string, status int) []byte {
		t.Helper()
		return activityCall(t, app, token, "POST", pagesPath, body, status)
	}
	pageBody := func(name string) string {
		return fmt.Sprintf(`{"namespace":%q,"name":%q,"region":%q}`, ns.Id, name, region.Id)
	}

	raw := create(pageBody("blog"), 200)
	var page pageJSON
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if !page.Enabled {
		t.Error("a page created without enabled should serve")
	}
	if page.Status != "unconfigured" || page.StatusReason != "Connect a volume to publish this page." {
		t.Errorf("status %q %q", page.Status, page.StatusReason)
	}
	if page.Host != "blog."+ns.GetString("slug")+".pages.test" || page.URL != "https://"+page.Host {
		t.Errorf("host %q url %q", page.Host, page.URL)
	}
	if page.RegionName != region.GetString("name") {
		t.Errorf("region_name %q", page.RegionName)
	}

	// One name per namespace, and a page never changes its name or region.
	create(pageBody("blog"), 400)
	create(pageBody("new"), 400)
	create(pageBody("www"), 400)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, `{"name":"shop"}`, 400)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, fmt.Sprintf(`{"region":%q}`, "regionaaaaaaaaa"), 400)
	if raw = activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, `{"spa":true}`, 200); !strings.Contains(string(raw), `"spa":true`) {
		t.Error("spa wasn't saved")
	}

	// The root folder is stored with one leading slash and no trailing or doubled ones.
	if raw = activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, `{"root":"build//site/"}`, 200); !strings.Contains(string(raw), `"root":"/build/site"`) {
		t.Errorf("root wasn't normalized: %s", raw)
	}
	for _, bad := range []string{"../etc", "a/./b", `a\\b`} {
		activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, fmt.Sprintf(`{"root":%q}`, bad), 400)
	}
	if raw = activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, `{"root":""}`, 200); !strings.Contains(string(raw), `"root":"/"`) {
		t.Errorf("an empty root should be stored as /: %s", raw)
	}

	// A volume must be public, standalone and in the page's region. Pages may share one.
	hidden := readyVolume(t, app, ns.Id, runner.GetString("pool"), "hidden", true, false)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, fmt.Sprintf(`{"volume":%q}`, hidden.Id), 400)
	data := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
	raw = activityCall(t, app, token, "PATCH", pagesPath+"/"+page.ID, fmt.Sprintf(`{"volume":%q}`, data.Id), 200)
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	if page.Status != "ready" || page.VolumeName != "data" || page.StatusReason != "" {
		t.Errorf("connected page: status %q volume_name %q reason %q", page.Status, page.VolumeName, page.StatusReason)
	}
	otherRaw := create(pageBody("other"), 200)
	var other pageJSON
	_ = json.Unmarshal(otherRaw, &other)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+other.ID, fmt.Sprintf(`{"volume":%q,"root":"docs"}`, data.Id), 200)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+other.ID, `{"volume":""}`, 200)

	// A page's volume can also be attached to a service, and the page keeps serving it. It
	// can't be deleted while a page serves it.
	volumes := "/api/collections/volumes/records/" + data.Id
	activityCall(t, app, token, "PATCH", volumes, fmt.Sprintf(`{"service":%q,"mount_path":"data"}`, svc.Id), 200)
	if raw = activityCall(t, app, token, "GET", pagesPath+"/"+page.ID, "", 200); !strings.Contains(string(raw), `"status":"ready"`) {
		t.Errorf("a page on an attached volume should serve: %s", raw)
	}
	activityCall(t, app, token, "PATCH", volumes, `{"service":""}`, 200)
	activityCall(t, app, token, "DELETE", volumes, "", 400)

	// Deleting the page leaves the volume.
	activityCall(t, app, token, "DELETE", pagesPath+"/"+page.ID, "", 204)
	if _, err := app.FindRecordById("volumes", data.Id); err != nil {
		t.Error("deleting a page removed its volume")
	}

	// Deleting a namespace deletes its pages.
	raw = activityCall(t, app, token, "POST", "/api/collections/namespaces/records", `{"slug":"pagegone","kind":"shared"}`, 200)
	var made struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &made)
	setConfig(t, app, "storage.direct_namespaces", []string{ns.Id, made.ID})
	create(fmt.Sprintf(`{"namespace":%q,"name":"gone","region":%q}`, made.ID, region.Id), 200)
	activityCall(t, app, token, "DELETE", "/api/collections/namespaces/records/"+made.ID, "", 204)
	if _, err := app.FindFirstRecordByData("pages", "name", "gone"); err == nil {
		t.Error("a namespace delete left its pages")
	}
}

func TestPagesAPIKeys(t *testing.T) {
	app, ns, region, _, _ := pagesFixture(t)
	session := userToken(t, app, "erin")
	readKey := issueKey(t, app, session, ns.Id, "read")
	writeKey := issueKey(t, app, session, ns.Id, "write")
	deleteKey := issueKey(t, app, session, ns.Id, "delete")
	body := fmt.Sprintf(`{"namespace":%q,"name":"keypage","region":%q}`, ns.Id, region.Id)

	activityCall(t, app, readKey.Token, "POST", pagesPath, body, 403)
	raw := activityCall(t, app, writeKey.Token, "POST", pagesPath, body, 200)
	var page pageJSON
	if err := json.Unmarshal(raw, &page); err != nil || !page.Enabled {
		t.Fatalf("key create: %v %+v body=%s", err, page, raw)
	}
	activityCall(t, app, readKey.Token, "GET", pagesPath+"?namespace="+ns.Id, "", 200)
	activityCall(t, app, writeKey.Token, "DELETE", pagesPath+"/"+page.ID, "", 403)
	activityCall(t, app, deleteKey.Token, "DELETE", pagesPath+"/"+page.ID, "", 204)
}

func TestPageStatus(t *testing.T) {
	check := func(t *testing.T, app core.App, page *core.Record, want, reason string, available bool) {
		t.Helper()
		status, gotReason, gotAvailable := pageStatus(app, page)
		if status != want || gotReason != reason || gotAvailable != available {
			t.Errorf("got %q %q %v, want %q %q %v", status, gotReason, gotAvailable, want, reason, available)
		}
	}

	t.Run("disabled", func(t *testing.T) {
		app, ns, region, _, _ := pagesFixture(t)
		page := newPage(t, app, ns, region, "blog", "")
		page.Set("enabled", false)
		if err := app.Save(page); err != nil {
			t.Fatal(err)
		}
		check(t, app, page, "disabled", "This page is turned off.", false)
	})
	t.Run("needs direct S3", func(t *testing.T) {
		app, ns, region, _, _ := pagesFixture(t)
		page := newPage(t, app, ns, region, "blog", "")
		setConfig(t, app, "storage.direct_namespaces", []string{})
		check(t, app, page, "needs_direct_s3", "Static sites aren't enabled for this namespace. Contact the platform operator.", false)
	})
	t.Run("unconfigured", func(t *testing.T) {
		app, ns, region, _, _ := pagesFixture(t)
		page := newPage(t, app, ns, region, "blog", "")
		check(t, app, page, "unconfigured", "Connect a volume to publish this page.", false)
	})
	t.Run("volume unavailable", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "pending", true, true)
		volume.Set("status", "pending")
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		page := newPage(t, app, ns, region, "blog", volume.Id)
		check(t, app, page, "volume_unavailable", "The connected volume isn't available right now.", false)
	})
	t.Run("wrong region", func(t *testing.T) {
		app, ns, region, _, _ := pagesFixture(t)
		far := mustCreate(t, app, "regions", map[string]any{"name": "far1", "display_name": "Far", "country": "US", "services_domain": "apps.far", "enabled": true})
		pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "farpool", "cpu_overcommit": 1, "memory_overcommit": 1, "region": far.Id})
		mustCreate(t, app, "runners", map[string]any{"name": "farvm", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef", "last_heartbeat": types.NowDateTime()})
		volume := readyVolume(t, app, ns.Id, pool.Id, "far", true, true)
		page := setPageVolume(t, app, newPage(t, app, ns, region, "blog", ""), volume.Id)
		check(t, app, page, "volume_wrong_region", "The connected volume is in another region.", false)
	})
	t.Run("attached volume", func(t *testing.T) {
		app, ns, region, runner, svc := pagesFixture(t)
		volume := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "pool": runner.GetString("pool"), "name": "busy", "size_mb": 1024, "s3": true, "public": true, "service": svc.Id, "mount_path": "data"})
		volume, err := app.FindRecordById("volumes", volume.Id)
		if err != nil {
			t.Fatal(err)
		}
		volume.Set("status", "ready")
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		page := setPageVolume(t, app, newPage(t, app, ns, region, "blog", ""), volume.Id)
		check(t, app, page, "ready", "", true)
	})
	t.Run("needs S3", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
		page := newPage(t, app, ns, region, "blog", volume.Id)
		volume.Set("s3", false)
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		check(t, app, page, "needs_s3", "Turn on S3 for the connected volume.", false)
	})
	t.Run("needs public", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
		page := newPage(t, app, ns, region, "blog", volume.Id)
		volume.Set("public", false)
		if err := app.Save(volume); err != nil {
			t.Fatal(err)
		}
		check(t, app, page, "needs_public", "Make the connected volume public.", false)
	})
	t.Run("namespace restricted", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
		page := newPage(t, app, ns, region, "blog", volume.Id)
		ns.Set("credits", -1)
		if err := app.Save(ns); err != nil {
			t.Fatal(err)
		}
		check(t, app, page, "namespace_restricted", "Add credits to this namespace to serve this page.", true)
	})
	t.Run("ready", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
		page := newPage(t, app, ns, region, "blog", volume.Id)
		check(t, app, page, "ready", "", true)
	})
}

func TestPageLimit(t *testing.T) {
	app, ns, region, _, _ := pagesFixture(t)
	token := userToken(t, app, "erin")
	create := func(name string, status int) {
		t.Helper()
		activityCall(t, app, token, "POST", pagesPath, fmt.Sprintf(`{"namespace":%q,"name":%q,"region":%q}`, ns.Id, name, region.Id), status)
	}
	setConfig(t, app, limitPagesKey, 1)
	create("one", 200)
	create("two", 400)
	ns.Set("limit_pages", 2)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	create("two", 200)
	ns.Set("limit_pages", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	create("three", 400)
}

// A volume turned private or without S3 later leaves its page editable; the page shows why it
// isn't served.
func TestPageKeepsVolumeThatChangedLater(t *testing.T) {
	app, ns, region, runner, _ := pagesFixture(t)
	token := userToken(t, app, "erin")
	volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
	page := newPage(t, app, ns, region, "blog", volume.Id)
	volume.Set("public", false)
	if err := app.Save(volume); err != nil {
		t.Fatal(err)
	}
	raw := activityCall(t, app, token, "PATCH", pagesPath+"/"+page.Id, `{"enabled":false}`, 200)
	var got pageJSON
	if err := json.Unmarshal(raw, &got); err != nil || got.Enabled || got.Volume != volume.Id {
		t.Fatalf("patch: %v %+v", err, got)
	}
	raw = activityCall(t, app, token, "PATCH", pagesPath+"/"+page.Id, `{"enabled":true}`, 200)
	if err := json.Unmarshal(raw, &got); err != nil || got.Status != "needs_public" {
		t.Fatalf("status after re-enabling: %v %+v", err, got)
	}

	// Reconnecting a private volume is still checked.
	activityCall(t, app, token, "PATCH", pagesPath+"/"+page.Id, `{"volume":""}`, 200)
	activityCall(t, app, token, "PATCH", pagesPath+"/"+page.Id, fmt.Sprintf(`{"volume":%q}`, volume.Id), 400)
}

// Page mutations record one event each, naming the user or key that made them, in the page's
// namespace only. Reads and refused probes from another namespace record nothing.
func TestPageActivity(t *testing.T) {
	app, ns, region, _, _ := pagesFixture(t)
	erin, err := app.FindFirstRecordByData("users", "handle", "erin")
	if err != nil {
		t.Fatal(err)
	}
	session := userToken(t, app, "erin")
	writeKey := issueKey(t, app, session, ns.Id, "write")
	deleteKey := issueKey(t, app, session, ns.Id, "delete")
	events := func(filter string) []*core.Record {
		t.Helper()
		rows, err := app.FindRecordsByFilter("activity_events", filter, "sequence", 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		return rows
	}
	base := len(events("resource_type = 'page'"))

	raw := activityCall(t, app, session, "POST", pagesPath, fmt.Sprintf(`{"namespace":%q,"name":"blog","region":%q}`, ns.Id, region.Id), 200)
	var page pageJSON
	if err := json.Unmarshal(raw, &page); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, writeKey.Token, "PATCH", pagesPath+"/"+page.ID, `{"spa":true}`, 200)
	activityCall(t, app, session, "GET", pagesPath+"/"+page.ID, "", 200)
	activityCall(t, app, session, "GET", pagesPath+"?filter=namespace='"+ns.Id+"'", "", 200)

	// Someone outside the namespace can't see the page, and their probes stay out of its feed.
	stranger, err := newUser(t, app, "page-stranger")
	if err != nil {
		t.Fatal(err)
	}
	strangerToken, _ := stranger.NewAuthToken()
	activityCall(t, app, strangerToken, "PATCH", pagesPath+"/"+page.ID, `{"spa":false}`, 404)
	activityCall(t, app, strangerToken, "DELETE", pagesPath+"/"+page.ID, "", 404)

	activityCall(t, app, deleteKey.Token, "DELETE", pagesPath+"/"+page.ID, "", 204)

	rows := events("resource_type = 'page'")
	if len(rows) != base+3 {
		for _, row := range rows {
			t.Log(string(activityJSON(row)))
		}
		t.Fatalf("got %d page events, want %d", len(rows), base+3)
	}
	want := []struct{ action, actorKind, actor string }{
		{"page.created", "user", erin.Id},
		{"page.updated", "api_key", writeKey.ID},
		{"page.deleted", "api_key", deleteKey.ID},
	}
	for i, w := range want {
		event := rows[base+i]
		if event.GetString("action") != w.action || event.GetString("actor_kind") != w.actorKind || event.GetString("actor_id") != w.actor ||
			event.GetString("namespace") != ns.Id || event.GetString("resource_id") != page.ID || event.GetString("resource_name") != "blog" || event.GetString("result") != "succeeded" {
			t.Errorf("event %d: %s", i, activityJSON(event))
		}
	}
	if !strings.Contains(rows[base+1].GetString("details"), "spa") {
		t.Errorf("update details: %s", rows[base+1].GetString("details"))
	}
	if n := len(events("actor_id = '" + stranger.Id + "'")); n != 0 {
		t.Errorf("a stranger's probes recorded %d events", n)
	}
}
