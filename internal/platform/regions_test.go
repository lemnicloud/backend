package platform

import (
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// secondRegion adds a region with its own pool, tier group, x1 tier and the fixture's runtime,
// beside the test region.
func secondRegion(t *testing.T, app core.App, runtimeID string) (region, pool, tier *core.Record) {
	t.Helper()
	region = mustCreate(t, app, "regions", map[string]any{"name": "jkt1", "display_name": "Jakarta", "country": "ID", "services_domain": "jkt.example.com", "s3_domain": "s3-jkt.example.com", "enabled": true, "sort_order": 1})
	pool = mustCreate(t, app, "runner_pools", map[string]any{"name": "jkt-x", "cpu_overcommit": 1, "memory_overcommit": 1, "region": region.Id})
	tier = mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	rt, err := app.FindRecordById("runtimes", runtimeID)
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("pools", append(rt.GetStringSlice("pools"), pool.Id))
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	return region, pool, tier
}

// Tier and group names are unique within a region, so each region can have its own x1.
func TestTierNamesAreUniquePerRegion(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	_, pool, _ := secondRegion(t, app, svc.GetString("runtime"))
	// Another ax1 in the test region is refused; the one in jkt1 above was allowed.
	if _, err := create(t, app, "tiers", map[string]any{"name": "ax1", "pool": firstRecordID(t, app, "runner_pools"), "cpu": 1, "memory_mb": 512, "enabled": true}); err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("a second ax1 in one region was accepted: %v", err)
	}
	if _, err := create(t, app, "tier_groups", map[string]any{"name": "g" + pool.Id, "pool": pool.Id}); err == nil {
		t.Fatal("a second group of the same name in one region was accepted")
	}
}

// Users are offered only the tier groups of enabled regions, each carrying its region, in
// region order; regions lists the regions with tiers on offer.
func TestModelsAndRegionsByRegion(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	region, _, _ := secondRegion(t, app, svc.GetString("runtime"))
	models, err := ListModels(app)
	if err != nil || len(models) != 2 || models[0].Region.Name != "test1" || models[1].Region.Name != "jkt1" || models[1].Region.ServicesDomain != "jkt.example.com" {
		t.Fatalf("models by region: %+v %v", models, err)
	}
	// A pool without a region offers nothing.
	orphan := mustCreate(t, app, "runner_pools", map[string]any{"name": "orphan", "cpu_overcommit": 1, "memory_overcommit": 1})
	if _, err := app.DB().NewQuery("UPDATE runner_pools SET region = '' WHERE id = {:id}").Bind(map[string]any{"id": orphan.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "tiers", map[string]any{"name": "orphan1", "pool": orphan.Id, "cpu": 1, "memory_mb": 512, "enabled": true, "public": true})
	region, _ = app.FindRecordById("regions", region.Id)
	region.Set("enabled", false)
	if err := app.Save(region); err != nil {
		t.Fatal(err)
	}
	models, _ = ListModels(app)
	if len(models) != 1 || models[0].Region.Name != "test1" {
		t.Fatalf("a disabled region or a pool without one was offered: %+v", models)
	}
	token := userToken(t, app, "erin")
	raw := activityCall(t, app, token, "GET", "/api/platform/regions", "", 200)
	if !strings.Contains(string(raw), `"name":"test1"`) || strings.Contains(string(raw), "jkt1") {
		t.Fatalf("regions: %s", raw)
	}
}

// A service's network must be in its region; a network made before regions takes the region of
// the first service saved in it, and a network's region can't change.
func TestNetworksStayInTheirRegion(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	region, _, jktTier := secondRegion(t, app, svc.GetString("runtime"))
	ns := svc.GetString("namespace")
	jkt := mustCreate(t, app, "networks", map[string]any{"namespace": ns, "name": "jakarta", "ip_range": "10.80.0.0/24", "region": region.Id})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("network", jkt.Id)
	if err := app.Save(svc); err == nil || !strings.Contains(err.Error(), "Jakarta") {
		t.Fatalf("a service joined a network in another region: %v", err)
	}
	// Moving the service to jkt1 makes the network fit.
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("tier", jktTier.Id)
	svc.Set("network", jkt.Id)
	if err := app.Save(svc); err != nil {
		t.Fatalf("a service in jkt1 couldn't join a jkt1 network: %v", err)
	}
	if got := serviceDomain(app, svc); got != "jkt.example.com" {
		t.Fatalf("service domain = %q", got)
	}
	// A legacy network without a region takes the first service's.
	legacy := mustCreate(t, app, "networks", map[string]any{"namespace": ns, "name": "legacy", "ip_range": "10.81.0.0/24"})
	if _, err := app.DB().NewQuery("UPDATE networks SET region = '' WHERE id = {:id}").Bind(map[string]any{"id": legacy.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("network", legacy.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	legacy, _ = app.FindRecordById("networks", legacy.Id)
	if legacy.GetString("region") != region.Id {
		t.Fatalf("legacy network region = %q", legacy.GetString("region"))
	}
	legacy.Set("region", testRegion(t, app).Id)
	if err := app.Save(legacy); err == nil {
		t.Fatal("a network's region changed")
	}
	if _, err := create(t, app, "networks", map[string]any{"namespace": ns, "name": "nowhere", "ip_range": "10.82.0.0/24", "region": "missing"}); err == nil {
		t.Fatal("a network without a real region was created")
	}
}

// An edge serves only its region's services, on that region's domain, and asks for that
// region's certificates; a runner trusts only its region's edges for S3.
func TestEdgesServeOnlyTheirRegion(t *testing.T) {
	app, svc, _ := domainFixture(t)
	region, _, jktTier := secondRegion(t, app, svc.GetString("runtime"))
	home := kproxyEdge(t, app)
	away := mustCreate(t, app, "edges", map[string]any{"name": "jkt-edge", "region": region.Id, "token_hash": strings.Repeat("b", 64), "dns_provider": "cloudflare"})
	home, _ = app.FindRecordById("edges", home.Id)
	home.Set("dns_provider", "cloudflare")
	if err := app.Save(home); err != nil {
		t.Fatal(err)
	}
	hosts := func(edge *core.Record) string {
		t.Helper()
		snap, err := renderKproxySnapshot(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range snap.Routes {
			out = append(out, r.Hosts...)
		}
		return strings.Join(out, " ")
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	host := "hello." + ns.GetString("slug") + ".apps.example.com"
	if got := hosts(home); !strings.Contains(got, host) {
		t.Fatalf("home edge routes %q lack %s", got, host)
	}
	if got := hosts(away); got != "" {
		t.Fatalf("the jkt1 edge serves another region: %q", got)
	}
	needs, err := certificateNeeds(app, away)
	if err != nil || len(needs) != 0 {
		t.Fatalf("the jkt1 edge needs certificates for another region: %+v %v", needs, err)
	}
	// Moving the service moves its routes, on jkt1's domain, and sends its domain back to pending.
	d, _ := app.FindFirstRecordByData("domains", "service", svc.Id)
	d.Set("verified_at", types.NowDateTime())
	d.Set("verified_target", domainTarget(app, svc))
	d.Set("status", "ready")
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("tier", jktTier.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if got := hosts(away); !strings.Contains(got, "hello."+ns.GetString("slug")+".jkt.example.com") {
		t.Fatalf("jkt1 edge routes after the move: %q", got)
	}
	if got := hosts(home); strings.Contains(got, "hello.") {
		t.Fatalf("home edge still routes the moved service: %q", got)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if d.GetString("status") != "pending" || !d.GetDateTime("verified_at").IsZero() {
		t.Fatalf("domain after a region move: %s %v", d.GetString("status"), d.GetDateTime("verified_at"))
	}
	// Probes go to the region's edge when it has an address.
	away, _ = app.FindRecordById("edges", away.Id)
	away.Set("private_address", "10.9.0.2")
	if err := app.Save(away); err != nil {
		t.Fatal(err)
	}
	if got := edgeDialAddress(app, region.Id); got != "10.9.0.2:443" {
		t.Fatalf("edge dial address = %q", got)
	}
	if got := edgeDialAddress(app, testRegion(t, app).Id); got != "127.0.0.1:443" {
		t.Fatalf("fallback dial address = %q", got)
	}
}

// Region domains may not equal or nest with each other, in this region or across regions.
// A region's Pages domain keeps custom domains off page hostnames.
func TestRegionDomainsDoNotNest(t *testing.T) {
	app := newApp(t)
	home := testRegion(t, app) // services_domain apps.test
	for _, tc := range []struct {
		name   string
		fields map[string]any
	}{
		{"equal services", map[string]any{"services_domain": "apps.test"}},
		{"under services", map[string]any{"services_domain": "pages.apps.test"}},
		{"above services", map[string]any{"services_domain": "test"}},
		{"own s3", map[string]any{"services_domain": "one.example.com", "s3_domain": "s3.one.example.com"}},
		{"own pages", map[string]any{"services_domain": "two.example.com", "pages_domain": "two.example.com"}},
	} {
		fields := map[string]any{"name": strings.ReplaceAll(tc.name, " ", "-"), "display_name": "Bad", "country": "SG", "enabled": true}
		for k, v := range tc.fields {
			fields[k] = v
		}
		if _, err := create(t, app, "regions", fields); err == nil || !strings.Contains(err.Error(), "overlaps") {
			t.Errorf("%s was accepted: %v", tc.name, err)
		}
	}

	// A label boundary is not nesting, and empty values are ignored.
	if _, err := create(t, app, "regions", map[string]any{"name": "boundary", "display_name": "Boundary", "country": "SG", "services_domain": "ba.test", "enabled": true}); err != nil {
		t.Errorf("ba.test was taken for apps.test: %v", err)
	}

	// Across regions, a new region may not use or sit inside another region's domains.
	secondRegion(t, app, mustCreate(t, app, "runtimes", map[string]any{"name": "pagesrt", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "enabled": true}).Id)
	for _, domain := range []string{"jkt.example.com", "pages.jkt.example.com"} {
		if _, err := create(t, app, "regions", map[string]any{"name": "cross" + strings.ReplaceAll(domain, ".", "-"), "display_name": "Cross", "country": "SG", "services_domain": domain, "enabled": true}); err == nil {
			t.Errorf("%s was taken for another region's domain", domain)
		}
	}

	// A custom domain may not be a page hostname or sit under the Pages domain.
	home, _ = app.FindRecordById("regions", home.Id)
	home.Set("pages_domain", "pages.test")
	if err := app.Save(home); err != nil {
		t.Fatal(err)
	}
	if customHostnameAllowed(app, "blog.pages.test") || customHostnameAllowed(app, "pages.test") {
		t.Error("a custom domain under the Pages domain was allowed")
	}
	if !customHostnameAllowed(app, "notpages.test") {
		t.Error("an unrelated custom domain was refused")
	}
}
