package platform

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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

func TestCustomDomainCaddyPolicies(t *testing.T) {
	app, svc, d := domainFixture(t)
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge", "admin_url": "http://127.0.0.1:2019", "tls_dns_provider": map[string]any{"name": "cloudflare", "api_token": "{env.CLOUDFLARE_API_TOKEN}"}})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), d.GetString("hostname")) {
		t.Fatal("unverified domain routed")
	}
	target := domainTarget(app, svc)
	if err := saveDomainDNS(app, d.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"wildcard", "files", "internal"} {
		t.Run(mode, func(t *testing.T) {
			if mode != "wildcard" {
				edge.Set("tls_dns_provider", nil)
			}
			if mode == "files" {
				edge.Set("tls_certificate", "/cert.pem")
				edge.Set("tls_key", "/key.pem")
			}
			if mode == "internal" {
				edge.Set("tls_certificate", "")
				edge.Set("tls_key", "")
			}
			raw, err = renderCaddyConfig(app, edge)
			if err != nil {
				t.Fatal(err)
			}
			var cfg struct {
				Apps struct {
					TLS struct {
						Automation struct {
							Policies []struct {
								Subjects []string         `json:"subjects"`
								Issuers  []map[string]any `json:"issuers"`
								OnDemand bool             `json:"on_demand"`
							} `json:"policies"`
						} `json:"automation"`
					} `json:"tls"`
				} `json:"apps"`
			}
			if err := json.Unmarshal(raw, &cfg); err != nil {
				t.Fatal(err)
			}
			policy := cfg.Apps.TLS.Automation.Policies[0]
			if len(policy.Subjects) != 1 || policy.Subjects[0] != d.GetString("hostname") || !policy.OnDemand || policy.Issuers[0]["module"] != "acme" {
				t.Fatalf("custom policy = %+v", policy)
			}
			if strings.Contains(string(raw), `"subjects":["app.customer.com"],"issuers":[{"module":"internal"}]`) {
				t.Fatal("custom domain uses internal CA")
			}
			if !strings.Contains(string(raw), domainProbePath) || !strings.Contains(string(raw), `"status_code":503`) {
				t.Fatal("missing readiness route or stopped-service response")
			}
		})
	}
	if err := app.Delete(d); err != nil {
		t.Fatal(err)
	}
	raw, err = renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "app.customer.com") {
		t.Fatal("deleted domain still routed")
	}
}

func TestDomainAPI(t *testing.T) {
	app, svc, d := domainFixture(t)
	outsider, err := newUser(t, app, "outsider")
	if err != nil {
		t.Fatal(err)
	}
	viewer, err := newUser(t, app, "viewer")
	if err != nil {
		t.Fatal(err)
	}
	if err := addMember(app, svc.GetString("namespace"), viewer.Id, "viewer"); err != nil {
		t.Fatal(err)
	}
	developer, err := newUser(t, app, "developer")
	if err != nil {
		t.Fatal(err)
	}
	if err := addMember(app, svc.GetString("namespace"), developer.Id, "developer"); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	request := func(method, path, handle, body string, want int) string {
		t.Helper()
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if handle != "" {
			req.Header.Set("Authorization", userToken(t, app, handle))
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		if res.StatusCode != want {
			t.Fatalf("%s %s as %s = %d (%s), want %d", method, path, handle, res.StatusCode, raw, want)
		}
		return string(raw)
	}
	base := "/api/services/" + svc.Id + "/domains"
	request("POST", base, "", `{"hostname":"new.customer.com"}`, 401)
	for _, user := range []string{outsider.GetString("handle"), "viewer", "developer"} {
		request("POST", base, user, `{"hostname":"new.customer.com"}`, 404)
		request("DELETE", base+"/"+d.Id, user, "", 404)
	}
	request("GET", "/api/collections/domains/records/"+d.Id, "outsider", "", 404)
	request("GET", "/api/collections/domains/records/"+d.Id, "viewer", "", 200)
	request("PATCH", "/api/collections/domains/records/"+d.Id, "erin", `{"status":"ready","verified_at":"2026-01-01 00:00:00.000Z"}`, 403)
	request("POST", base, "erin", `{"hostname":"co.uk"}`, 400)
	// A root domain is accepted, verified with TXT, and can't switch to a CNAME.
	var apex struct {
		ID     string
		Apex   bool   `json:"apex"`
		Method string `json:"verification_method"`
	}
	_ = json.Unmarshal([]byte(request("POST", base, "erin", `{"hostname":"Customer.com"}`, 201)), &apex)
	if !apex.Apex || apex.Method != "txt" {
		t.Fatalf("root domain = %+v", apex)
	}
	request("PUT", base+"/"+apex.ID+"/verification", "erin", `{"method":"cname"}`, 400)
	request("PUT", base+"/"+apex.ID+"/verification", "erin", `{"method":"txt"}`, 200)
	request("POST", base, "erin", `{"hostname":"foo.apps.example.com"}`, 400)
	request("POST", base, "erin", `{"hostname":"app.customer.com"}`, 400)
	var created struct{ ID string }
	_ = json.Unmarshal([]byte(request("POST", base, "erin", `{"hostname":" New.Customer.com. "}`, 201)), &created)
	request("POST", base+"/"+d.Id+"/check", "erin", "", 429)
	request("GET", "/internal/tls/ask?domain=app.customer.com", "", "", 404)
	target := domainTarget(app, svc)
	if err := saveDomainDNS(app, d.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	request("GET", "/internal/tls/ask?domain=app.customer.com", "", "", 200)

	request("PUT", base+"/"+d.Id+"/redirect", "developer", `{"enabled":true}`, 404)
	request("PUT", base+"/"+created.ID+"/redirect", "erin", `{"enabled":true}`, 400)
	request("PUT", base+"/"+d.Id+"/redirect", "erin", `{"enabled":true}`, 200)
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"Location":["https://app.customer.com{http.request.uri}"]`) || !strings.Contains(string(raw), `"status_code":308`) {
		t.Fatal("service hostname does not redirect to the custom domain")
	}
	request("PUT", base+"/"+d.Id+"/redirect", "erin", `{"enabled":false}`, 200)
	if raw, _ = renderCaddyConfig(app, edge); strings.Contains(string(raw), `"status_code":308`) {
		t.Fatal("redirect still rendered after disabling")
	}
	request("DELETE", base+"/"+d.Id, "erin", "", 204)
	request("GET", "/internal/tls/ask?domain=app.customer.com", "", "", 404)
	erin, _ := app.FindFirstRecordByData("users", "handle", "erin")
	erin.Set("approved", false)
	if err := app.Save(erin); err != nil {
		t.Fatal(err)
	}
	request("POST", base, "erin", `{"hostname":"other.customer.com"}`, 403)
}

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
func TestDomainCaddyValidation(t *testing.T) {
	binary := os.Getenv("ANGEL_CADDY_TEST_BINARY")
	if binary == "" {
		t.Skip("set ANGEL_CADDY_TEST_BINARY to validate with Caddy")
	}
	app, svc, d := domainFixture(t)
	target := domainTarget(app, svc)
	if err := saveDomainDNS(app, d.Id, target, target, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge", "admin_url": "http://127.0.0.1:2019"})
	validate := func() {
		t.Helper()
		raw, err := renderCaddyConfig(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		config := filepath.Join(dir, "caddy.json")
		if err := os.WriteFile(config, raw, 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(binary, "validate", "--config", config)
		cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+dir, "XDG_CONFIG_HOME="+dir, "ANGEL_CADDY_LOG_DIR="+dir)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Caddy validation failed: %v\n%s", err, out)
		}
	}
	validate()
	d, _ = app.FindRecordById("domains", d.Id)
	d.Set("redirect_default", true)
	uploadTestCertificate(t, app, d, []string{"app.customer.com"})
	validate()
}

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
