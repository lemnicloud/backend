package platform

import (
	"strconv"
	"testing"

	edgev1 "angelcloud/backend/api/edge/v1"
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
	if !site.Available || site.VolumeId != volume.Id || site.VolumeName != "blog-data" {
		t.Fatalf("connected page site: %+v", site)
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
