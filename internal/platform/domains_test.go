package platform

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func domainFixture(t testing.TB) (*tests.TestApp, *core.Record, *core.Record) {
	t.Helper()
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.example.com"})
	mustCreate(t, app, "platform_config", map[string]any{"key": "edge.tls_ask_url", "scope": "global", "value": "http://127.0.0.1:3000/internal/tls/ask"})
	mustCreate(t, app, "domain_targets", map[string]any{"hostname": domainTarget(app, svc), "service_id": svc.Id})
	d := mustCreate(t, app, "domains", map[string]any{"hostname": "app.customer.com", "namespace": svc.GetString("namespace"), "service": svc.Id, "status": "pending", "last_checked_at": types.NowDateTime()})
	return app, svc, d
}

func TestCustomHostnameValidation(t *testing.T) {
	for _, host := range []string{"https://app.example.com", "app.example.com:443", "*.example.com", "127.0.0.1", "localhost", "co.uk", "github.io", "foo.local", "app..example.com", "-app.example.com"} {
		if got, err := normalizeCustomHostname(host); err == nil {
			t.Errorf("accepted %q as %q", host, got)
		}
	}
	for raw, want := range map[string]string{" App.Example.COM. ": "app.example.com", "shop.example.co.uk": "shop.example.co.uk", "bücher.example.com": "xn--bcher-kva.example.com", "Example.com": "example.com", "example.co.uk": "example.co.uk"} {
		if got, err := normalizeCustomHostname(raw); err != nil || got != want {
			t.Errorf("%s = %s, %v", raw, got, err)
		}
	}
	for host, want := range map[string]bool{"example.com": true, "example.co.uk": true, "app.example.com": false, "shop.example.co.uk": false} {
		if isApexHostname(host) != want {
			t.Errorf("isApexHostname(%s) = %v", host, !want)
		}
	}
}

func TestDomainVerificationLifecycle(t *testing.T) {
	app, svc, d := domainFixture(t)
	target := domainTarget(app, svc)
	now := time.Now()
	save := func(cname string, err error, at time.Time) {
		t.Helper()
		if err := saveDomainDNS(app, d.Id, target, cname, err, at); err != nil {
			t.Fatal(err)
		}
		d, _ = app.FindRecordById("domains", d.Id)
	}
	save("app.customer.com", nil, now) // an A record pointing to our IP is not proof
	if domainActive(app, d) {
		t.Fatal("accepted a non-CNAME")
	}
	save(target, nil, now)
	if !domainActive(app, d) || d.GetString("status") != "configuring" {
		t.Fatal("matching CNAME did not activate route")
	}
	save("", errors.New("temporary timeout"), now.Add(time.Hour))
	if !domainActive(app, d) || d.GetString("status") != "attention" {
		t.Fatal("temporary DNS failure immediately removed route")
	}
	save("", errors.New("still missing"), now.Add(26*time.Hour))
	if domainActive(app, d) {
		t.Fatal("DNS failure beyond grace retained route")
	}
	save(target, nil, now.Add(27*time.Hour))
	if !domainActive(app, d) {
		t.Fatal("DNS recovery did not activate route")
	}
	moveServicesDomain(t, app, "apps2.example.com")
	svc, _ = app.FindRecordById("services", svc.Id)
	d, _ = app.FindRecordById("domains", d.Id)
	if domainActive(app, d) || d.GetString("status") != "pending" {
		t.Fatal("a new service hostname retained verification")
	}
	if err := saveDomainDNS(app, d.Id, target, target, nil, now); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if domainActive(app, d) {
		t.Fatal("stale in-flight DNS result reactivated domain")
	}
	newTarget := domainTarget(app, svc)
	if err := saveDomainDNS(app, d.Id, newTarget, newTarget, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if !domainActive(app, d) {
		t.Fatal("could not reverify renamed service")
	}
	if err := app.Delete(svc); err != nil {
		t.Fatal(err)
	}
	if _, err := app.FindRecordById("domains", d.Id); err == nil {
		t.Fatal("service deletion retained binding")
	}
	if _, err := app.FindFirstRecordByData("domain_targets", "hostname", target); err != nil {
		t.Fatal("service deletion lost hostname tombstone")
	}
}

// A root domain is accepted, verified with TXT, and can't switch to a CNAME.

func TestDomainExpiryAndTargetOwnership(t *testing.T) {
	app, svc, d := domainFixture(t)
	d.Set("expires_at", types.NowDateTime().Add(-time.Hour))
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
	p := &Platform{app: app}
	p.recheckDomains(context.Background())
	if _, err := app.FindRecordById("domains", d.Id); err == nil {
		t.Fatal("expired pending claim retained")
	}
	target := domainTarget(app, svc)
	claim, _ := app.FindFirstRecordByData("domain_targets", "hostname", target)
	claim.Set("service_id", "previous-service")
	if err := app.Save(claim); err != nil {
		t.Fatal(err)
	}
	d = mustCreate(t, app, "domains", map[string]any{"hostname": "app.customer.com", "namespace": svc.GetString("namespace"), "service": svc.Id, "status": "pending"})
	if err := saveDomainDNS(app, d.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if domainActive(app, d) || d.GetString("status") != "attention" || !strings.Contains(d.GetString("last_error"), "Rename") {
		t.Fatal("reused service hostname inherited ownership or did not explain recovery")
	}
}

func TestDomainHTTPSProbe(t *testing.T) {
	marker := "domain-record-id"
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != domainProbePath {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		if marker == "redirect" {
			http.Redirect(w, r, "https://elsewhere.example.com", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, marker)
	}))
	defer server.Close()
	host := server.Certificate().DNSNames[0]
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig.ServerName = host
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	if err := probeDomainHTTPSWithTransport(context.Background(), host, "domain-record-id", transport); err != nil {
		t.Fatal(err)
	}
	marker = "wrong-service"
	if err := probeDomainHTTPSWithTransport(context.Background(), host, "domain-record-id", transport); err == nil {
		t.Fatal("accepted wrong edge marker")
	}
	marker = "redirect"
	if err := probeDomainHTTPSWithTransport(context.Background(), host, "domain-record-id", transport); err == nil {
		t.Fatal("followed a redirect")
	}
	transport.TLSClientConfig.RootCAs = nil
	if err := probeDomainHTTPSWithTransport(context.Background(), host, "domain-record-id", transport); err == nil {
		t.Fatal("accepted an untrusted certificate")
	}
}

// Optional integration check against the actual Caddy executable. It validates
// without starting listeners, issuing certificates, or changing a running edge.

// moveServicesDomain changes services.domain, which changes every service's hostname. Services
// can't be renamed, so this is how a hostname changes.
func moveServicesDomain(t testing.TB, app core.App, domain string) {
	t.Helper()
	cfg, err := app.FindFirstRecordByData("platform_config", "key", "services.domain")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Set("value", domain)
	if err := app.Save(cfg); err != nil {
		t.Fatal(err)
	}
}
