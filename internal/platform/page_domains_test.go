package platform

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"net/url"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// pageDomainFixture is a namespace with a web service, a page, a pages domain and the TLS
// permission endpoint custom domains need.
func pageDomainFixture(t *testing.T) (app *tests.TestApp, ns, page, svc *core.Record) {
	t.Helper()
	app, ns, region, _, svc := pagesFixture(t)
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	page = newPage(t, app, ns, region, "docs", "")
	return app, ns, page, svc
}

func pageDomain(t *testing.T, app *tests.TestApp, ns, page *core.Record, hostname string) *core.Record {
	t.Helper()
	d := mustCreate(t, app, "domains", map[string]any{"namespace": ns.Id, "page": page.Id, "hostname": hostname, "status": "pending", "verification_method": "cname", "verification_token": "token-" + page.Id, "certificate_mode": "automatic"})
	d, err := app.FindRecordById("domains", d.Id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func newServiceDomain(t *testing.T, app *tests.TestApp, ns, svc *core.Record, hostname string) *core.Record {
	t.Helper()
	d := mustCreate(t, app, "domains", map[string]any{"namespace": ns.Id, "service": svc.Id, "hostname": hostname, "status": "pending", "verification_method": "cname", "verification_token": "token-" + svc.Id, "certificate_mode": "automatic"})
	d, err := app.FindRecordById("domains", d.Id)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPageDomainOwnership(t *testing.T) {
	app, ns, page, svc := pageDomainFixture(t)
	save := func(fields map[string]any) error {
		col, _ := app.FindCollectionByNameOrId("domains")
		r := core.NewRecord(col)
		r.Load(fields)
		return app.Save(r)
	}
	if err := save(map[string]any{"namespace": ns.Id, "hostname": "both.example.com", "service": svc.Id, "page": page.Id, "status": "pending"}); err == nil {
		t.Error("a domain with two owners was saved")
	}
	if err := save(map[string]any{"namespace": ns.Id, "hostname": "none.example.com", "status": "pending"}); err == nil {
		t.Error("a domain with no owner was saved")
	}
	elsewhere := mustCreate(t, app, "namespaces", map[string]any{"slug": "elsewhere", "kind": "shared"})
	if err := save(map[string]any{"namespace": elsewhere.Id, "hostname": "wrong.example.com", "page": page.Id, "status": "pending"}); err == nil || !strings.Contains(err.Error(), "namespace") {
		t.Errorf("a page domain in another namespace was saved: %v", err)
	}
	if err := save(map[string]any{"namespace": ns.Id, "hostname": "right.example.com", "page": page.Id, "status": "pending"}); err != nil {
		t.Errorf("a page domain was refused: %v", err)
	}
}

func TestPageDomainLifecycle(t *testing.T) {
	app, ns, page, svc := pageDomainFixture(t)
	token := userToken(t, app, "erin")
	base := "/api/pages/" + page.Id + "/domains"
	create := func(host string) *core.Record {
		t.Helper()
		raw := activityCall(t, app, token, "POST", base, fmt.Sprintf(`{"hostname":%q}`, host), 201)
		var created struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		d, err := app.FindRecordById("domains", created.ID)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}

	// A service domain first, then the page's own: the hostname is unique across owners.
	other := newServiceDomain(t, app, ns, svc, "shop.example.com")
	shopTarget := domainTarget(app, svc)
	if err := saveDomainDNS(app, other.Id, shopTarget, shopTarget, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	domain := create("app.example.com")
	if domain.GetString("page") != page.Id || domain.GetString("service") != "" || domain.GetString("namespace") != ns.Id {
		t.Fatalf("page domain saved wrong: %s", activityJSON(domain))
	}
	activityCall(t, app, token, "POST", base, `{"hostname":"shop.example.com"}`, 400)
	events, _ := app.FindAllRecords("activity_events")
	created := false
	for _, event := range events {
		if event.GetString("action") == "domain.created" && event.GetString("result") == "succeeded" && event.GetString("namespace") == ns.Id && event.GetString("resource_id") == domain.Id {
			created = true
		}
	}
	if !created {
		t.Fatalf("page domain activity: %s", activityJSON(events))
	}

	// The list is the records API, filtered by page.
	raw := activityCall(t, app, token, "GET", "/api/collections/domains/records?filter="+url.QueryEscape(`page = "`+page.Id+`"`), "", 200)
	if !strings.Contains(string(raw), "app.example.com") || strings.Contains(string(raw), "shop.example.com") {
		t.Fatalf("page domain list: %s", raw)
	}

	// CNAME verification uses the page's own address.
	target := pageHost(app, page)
	d, _ := app.FindRecordById("domains", domain.Id)
	if err := saveDomainDNS(app, d.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if !domainActive(app, d) || d.GetString("status") != "configuring" || d.GetString("verified_target") != target {
		t.Fatalf("page domain did not verify: %s", activityJSON(d))
	}

	// Redirect toggling keeps one target per page and needs a verified domain.
	if raw := activityCall(t, app, token, "PUT", base+"/"+d.Id+"/redirect", `{"enabled":true}`, 200); !strings.Contains(string(raw), `"redirect_default":true`) {
		t.Fatalf("redirect: %s", raw)
	}
	unverified := create("draft.example.com")
	activityCall(t, app, token, "PUT", base+"/"+unverified.Id+"/redirect", `{"enabled":true}`, 400)
	second := create("www.example.com")
	d2 := second
	if err := saveDomainDNS(app, d2.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	activityCall(t, app, token, "PUT", base+"/"+d2.Id+"/redirect", `{"enabled":true}`, 200)
	first, _ := app.FindRecordById("domains", d.Id)
	if first.GetBool("redirect_default") {
		t.Fatal("two domains redirect the page address")
	}

	// The snapshot carries the page's active domains, the redirect and the page address.
	edge := kproxyEdge(t, app)
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var site *edgev1.PageSite
	for _, s := range snap.PageSites {
		if s.PageId == page.Id {
			site = s
		}
	}
	if site == nil || len(site.Domains) != 2 || site.RedirectHost != "www.example.com" {
		t.Fatalf("snapshot page domains: %+v", site)
	}
	needs, err := certificateNeeds(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range needs {
		if n.subject == "app.example.com" && n.scope == ns.Id {
			found = true
		}
	}
	if !found {
		t.Fatal("certificate needs lack the active page domain")
	}

	// An uploaded certificate may not cover another owner's active hostname.
	if conflict := domainCertificateConflict(app, d, []string{"shop.example.com"}); conflict == "" || !strings.Contains(conflict, "service or page") {
		t.Fatalf("page certificate conflict: %s", conflict)
	}
}

func TestPageDomainTombstoneAndCaps(t *testing.T) {
	app, ns, page, _ := pageDomainFixture(t)
	token := userToken(t, app, "erin")
	base := "/api/pages/" + page.Id + "/domains"
	activityCall(t, app, token, "POST", base, `{"hostname":"app.example.com"}`, 201)

	// Deleting the page removes its domains but keeps the target claim.
	if err := app.Delete(page); err != nil {
		t.Fatal(err)
	}
	region := testRegion(t, app)
	recreated := newPage(t, app, ns, region, "docs", "")
	activityCall(t, app, token, "POST", "/api/pages/"+recreated.Id+"/domains", `{"hostname":"other.example.com"}`, 400)

	// A page caps at 20 of its own domains.
	big := newPage(t, app, ns, region, "big", "")
	for i := 0; i < 20; i++ {
		pageDomain(t, app, ns, big, fmt.Sprintf("d%d.example.com", i))
	}
	activityCall(t, app, token, "POST", "/api/pages/"+big.Id+"/domains", `{"hostname":"over.example.com"}`, 400)
}

func TestPageDomainSharedNamespaceCap(t *testing.T) {
	app, ns, page, svc := pageDomainFixture(t)
	token := userToken(t, app, "erin")
	// Fill the namespace with service domains; the page adds to the same pool.
	existing, _ := app.CountRecords("domains", dbx.HashExp{"namespace": ns.Id})
	for i := existing; i < maxNamespaceDomains; i++ {
		newServiceDomain(t, app, ns, svc, fmt.Sprintf("bulk%d.example.com", i))
	}
	activityCall(t, app, token, "POST", "/api/pages/"+page.Id+"/domains", `{"hostname":"over.example.com"}`, 400)
}

func TestPageDomainInvalidationPerOwner(t *testing.T) {
	app, ns, page, svc := pageDomainFixture(t)
	region := testRegion(t, app)
	target := pageHost(app, page)
	cname := pageDomain(t, app, ns, page, "cname.example.com")
	if err := saveDomainDNS(app, cname.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	txt := pageDomain(t, app, ns, page, "txt.example.com")
	txt.Set("verification_method", "txt")
	txt.Set("verification_token", "txt-token")
	if err := app.Save(txt); err != nil {
		t.Fatal(err)
	}
	if err := saveDomainTXT(app, txt.Id, target, "txt-token", []string{"txt-token"}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	service := newServiceDomain(t, app, ns, svc, "svc.example.com")
	if err := saveDomainDNS(app, service.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}

	// A pages-domain change moves page addresses only.
	region.Set("pages_domain", "newpages.test")
	if err := app.Save(region); err != nil {
		t.Fatal(err)
	}
	if d, _ := app.FindRecordById("domains", cname.Id); d.GetString("status") != "pending" || !strings.Contains(d.GetString("last_error"), "page address") {
		t.Fatalf("page domain after a pages-domain change: %s", activityJSON(d))
	}
	if d, _ := app.FindRecordById("domains", txt.Id); !domainActive(app, d) {
		t.Fatal("a TXT-verified page domain lost verification")
	}
	if d, _ := app.FindRecordById("domains", service.Id); d.GetString("status") == "pending" {
		t.Fatal("a pages-domain change reset a service domain")
	}
	// Re-verify the page domain against the new address so the next change is observable.
	newTarget := pageHost(app, page)
	if err := saveDomainDNS(app, cname.Id, newTarget, newTarget, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, _ := app.FindRecordById("domains", cname.Id); !domainActive(app, d) {
		t.Fatal("the page domain did not verify against the new page address")
	}

	// A services-domain change moves service addresses only.
	setConfig(t, app, "services.domain", "apps2.test")
	if d, _ := app.FindRecordById("domains", service.Id); d.GetString("status") != "pending" || !strings.Contains(d.GetString("last_error"), "service hostname") {
		t.Fatalf("service domain after a services-domain change: %s", activityJSON(d))
	}
	if d, _ := app.FindRecordById("domains", cname.Id); !domainActive(app, d) {
		t.Fatal("a services-domain change reset a page domain")
	}

	// A namespace slug change resets CNAME page domains and keeps TXT ones.
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	cname, _ = app.FindRecordById("domains", cname.Id)
	if err := saveDomainDNS(app, cname.Id, pageHost(app, page), pageHost(app, page), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	ns.Set("slug", "renamed")
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if d, _ := app.FindRecordById("domains", cname.Id); d.GetString("status") != "pending" || d.GetString("verified_at") != "" {
		t.Fatal("a namespace slug change left a CNAME page domain verified")
	}
	if d, _ := app.FindRecordById("domains", txt.Id); !domainActive(app, d) {
		t.Fatal("a namespace slug change reset a TXT page domain")
	}
}

func TestPageDomainPageDeleteRemovesDomains(t *testing.T) {
	app, _, page, _ := pageDomainFixture(t)
	token := userToken(t, app, "erin")
	activityCall(t, app, token, "POST", "/api/pages/"+page.Id+"/domains", `{"hostname":"app.example.com"}`, 201)
	if err := app.Delete(page); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("domains", dbx.HashExp{"page": page.Id}); n != 0 {
		t.Fatal("deleting a page kept its domains")
	}
	if n, _ := app.CountRecords("domain_targets", dbx.HashExp{"page_id": page.Id}); n != 1 {
		t.Fatal("deleting a page removed its target claim")
	}
}
