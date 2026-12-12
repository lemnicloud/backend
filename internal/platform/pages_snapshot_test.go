package platform

import (
	"strconv"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A region's edge receives its pages, available or not, and only its region's.
func TestKproxySnapshotPages(t *testing.T) {
	app, ns, region, runner, _ := pagesFixture(t)
	edge := kproxyEdge(t, app)
	render := func() *edgev1.Snapshot {
		t.Helper()
		snap, err := renderKproxySnapshot(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		return snap
	}

	// No pages: the domain is still there, so page hosts are known and answer 404.
	snap := render()
	if snap.PagesDomain != "pages.test" || len(snap.PageSites) != 0 {
		t.Fatalf("empty region: domain %q sites %d", snap.PagesDomain, len(snap.PageSites))
	}

	page := newPage(t, app, ns, region, "blog", "")
	snap = render()
	if len(snap.PageSites) != 1 {
		t.Fatalf("one page: %d sites", len(snap.PageSites))
	}
	site := snap.PageSites[0]
	if site.PageId != page.Id || site.PageName != "blog" || site.NamespaceId != ns.Id || site.NamespaceSlug != ns.GetString("slug") || site.Spa || site.Available || site.VolumeId != "" {
		t.Fatalf("unconfigured page site: %+v", site)
	}
	if site.LogsAccountId != strconv.Itoa(ns.GetInt("logs_account_id")) {
		t.Fatalf("logs account %q", site.LogsAccountId)
	}

	// Connecting a volume makes it available and names the volume.
	volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "blog-data", true, true)
	page.Set("volume", volume.Id)
	if err := app.Save(page); err != nil {
		t.Fatal(err)
	}
	snap = render()
	site = snap.PageSites[0]
	if !site.Available || site.VolumeId != volume.Id || site.VolumeName != "blog-data" || site.Root != "" {
		t.Fatalf("connected page site: %+v", site)
	}

	// The root folder rides along as stored.
	page.Set("root", "static")
	if err := app.Save(page); err != nil {
		t.Fatal(err)
	}
	if site = render().PageSites[0]; site.Root != "static" {
		t.Fatalf("root %q", site.Root)
	}
	page.Set("root", "")
	if err := app.Save(page); err != nil {
		t.Fatal(err)
	}

	// A verified custom domain rides along with its hostname and the redirect target.
	domain := mustCreate(t, app, "domains", map[string]any{"namespace": ns.Id, "page": page.Id, "hostname": "shop.example.com", "status": "pending", "verification_method": "cname", "certificate_mode": "automatic"})
	target := pageHost(app, page)
	if err := saveDomainDNS(app, domain.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	domain, _ = app.FindRecordById("domains", domain.Id)
	domain.Set("redirect_default", true)
	if err := app.Save(domain); err != nil {
		t.Fatal(err)
	}
	snap = render()
	site = snap.PageSites[0]
	if len(site.Domains) != 1 || site.Domains[0].Hostname != "shop.example.com" || site.Domains[0].DomainId != domain.Id || site.RedirectHost != "shop.example.com" {
		t.Fatalf("custom page domain in the snapshot: %+v", site)
	}

	// The revision changes with spa, and not with credits.
	before := snap.Revision
	page.Set("spa", true)
	if err := app.Save(page); err != nil {
		t.Fatal(err)
	}
	if got := render().Revision; got == before {
		t.Error("flipping spa kept the revision")
	}
	before = render().Revision
	ns.Set("credits", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	snap = render()
	if snap.Revision != before || !snap.PageSites[0].Available {
		t.Error("credits changed the snapshot")
	}

	// A page in another region stays out of this edge's snapshot.
	away := mustCreate(t, app, "regions", map[string]any{"name": "away1", "display_name": "Away", "country": "US", "services_domain": "apps.away", "pages_domain": "pages.away", "enabled": true})
	mustCreate(t, app, "pages", map[string]any{"namespace": ns.Id, "name": "awaypage", "region": away.Id, "enabled": true})
	for _, s := range render().PageSites {
		if s.PageName == "awaypage" {
			t.Fatal("a page in another region reached the edge")
		}
	}

	// A region without a pages domain sends no sites at all.
	region.Set("pages_domain", "")
	if err := app.Save(region); err != nil {
		t.Fatal(err)
	}
	if snap := render(); snap.PagesDomain != "" || len(snap.PageSites) != 0 {
		t.Fatalf("a region without a pages domain sent %d sites", len(snap.PageSites))
	}
}

// Each status pageStatus computes reaches the edge as available or not: only ready and
// namespace_restricted pages are served.
func TestKproxySnapshotPageAvailability(t *testing.T) {
	site := func(t *testing.T, app *tests.TestApp, edge, page *core.Record) *edgev1.PageSite {
		t.Helper()
		snap, err := renderKproxySnapshot(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range snap.PageSites {
			if s.PageId == page.Id {
				return s
			}
		}
		t.Fatalf("page %s missing from the snapshot", page.Id)
		return nil
	}
	save := func(t *testing.T, app core.App, record *core.Record, fields map[string]any) {
		t.Helper()
		for k, v := range fields {
			record.Set(k, v)
		}
		if err := app.Save(record); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name      string
		status    string
		available bool
		setup     func(t *testing.T, app *tests.TestApp, ns, region, runner, svc *core.Record) *core.Record
	}{
		{"disabled", "disabled", false, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			page := newPage(t, app, ns, region, "blog", volume.Id)
			save(t, app, page, map[string]any{"enabled": false})
			return page
		}},
		{"unconfigured", "unconfigured", false, func(t *testing.T, app *tests.TestApp, ns, region, _, _ *core.Record) *core.Record {
			return newPage(t, app, ns, region, "blog", "")
		}},
		{"volume unavailable", "volume_unavailable", false, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			page := newPage(t, app, ns, region, "blog", volume.Id)
			save(t, app, volume, map[string]any{"status": "pending"})
			return page
		}},
		{"wrong region", "volume_wrong_region", false, func(t *testing.T, app *tests.TestApp, ns, region, _, _ *core.Record) *core.Record {
			far := mustCreate(t, app, "regions", map[string]any{"name": "far1", "display_name": "Far", "country": "US", "services_domain": "apps.far", "enabled": true})
			pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "farpool", "cpu_overcommit": 1, "memory_overcommit": 1, "region": far.Id})
			mustCreate(t, app, "runners", map[string]any{"name": "farvm", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef", "last_heartbeat": types.NowDateTime()})
			volume := readyVolume(t, app, ns.Id, pool.Id, "far", true, true)
			return setPageVolume(t, app, newPage(t, app, ns, region, "blog", ""), volume.Id)
		}},
		{"volume in use", "volume_in_use", false, func(t *testing.T, app *tests.TestApp, ns, region, runner, svc *core.Record) *core.Record {
			volume := mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "pool": runner.GetString("pool"), "name": "busy", "size_mb": 1024, "s3": true, "public": true, "service": svc.Id, "mount_path": "data"})
			volume, err := app.FindRecordById("volumes", volume.Id)
			if err != nil {
				t.Fatal(err)
			}
			save(t, app, volume, map[string]any{"status": "ready"})
			return setPageVolume(t, app, newPage(t, app, ns, region, "blog", ""), volume.Id)
		}},
		{"needs S3", "needs_s3", false, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			page := newPage(t, app, ns, region, "blog", volume.Id)
			save(t, app, volume, map[string]any{"s3": false})
			return page
		}},
		{"needs public", "needs_public", false, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			page := newPage(t, app, ns, region, "blog", volume.Id)
			save(t, app, volume, map[string]any{"public": false})
			return page
		}},
		{"namespace restricted", "namespace_restricted", true, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			page := newPage(t, app, ns, region, "blog", volume.Id)
			save(t, app, ns, map[string]any{"credits": -1})
			return page
		}},
		{"ready", "ready", true, func(t *testing.T, app *tests.TestApp, ns, region, runner, _ *core.Record) *core.Record {
			volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
			return newPage(t, app, ns, region, "blog", volume.Id)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, ns, region, runner, svc := pagesFixture(t)
			page := c.setup(t, app, ns, region, runner, svc)
			if status, _, _ := pageStatus(app, page); status != c.status {
				t.Fatalf("status %q, want %q", status, c.status)
			}
			if got := site(t, app, kproxyEdge(t, app), page).Available; got != c.available {
				t.Errorf("available %v, want %v", got, c.available)
			}
		})
	}

	// A ready page stops being served when its namespace leaves storage.direct_namespaces, and
	// is served again when it returns.
	t.Run("needs direct S3", func(t *testing.T) {
		app, ns, region, runner, _ := pagesFixture(t)
		volume := readyVolume(t, app, ns.Id, runner.GetString("pool"), "data", true, true)
		page := newPage(t, app, ns, region, "blog", volume.Id)
		edge := kproxyEdge(t, app)
		if !site(t, app, edge, page).Available {
			t.Fatal("a ready page wasn't available")
		}
		setConfig(t, app, "storage.direct_namespaces", []string{})
		if status, _, _ := pageStatus(app, page); status != "needs_direct_s3" {
			t.Fatalf("status %q", status)
		}
		if site(t, app, edge, page).Available {
			t.Error("a page outside storage.direct_namespaces stayed available")
		}
		setConfig(t, app, "storage.direct_namespaces", []string{ns.Id})
		if !site(t, app, edge, page).Available {
			t.Error("the page didn't come back when its namespace returned")
		}
	})
}
