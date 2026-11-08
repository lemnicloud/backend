package platform

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func testPNG(t testing.TB, c color.Color) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 4, 4))
	img.Set(0, 0, c)
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// iconServer serves handler at every hostname, the way the local edge does.
func iconServer(t *testing.T, handler http.HandlerFunc) *http.Client {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	transport := server.Client().Transport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	transport.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", server.Listener.Addr().String())
	}
	return serviceIconClient(transport)
}

func TestIconLinksOrder(t *testing.T) {
	page := `<!doctype html><html><head>
		<link rel="apple-touch-icon" href="/apple.png">
		<link rel="shortcut icon" href="/favicon-16.png" sizes="16x16">
		<link rel="stylesheet" href="/app.css">
		<link rel="icon" href="/favicon-32.png" sizes="16x16 32x32">
		<link rel="icon" type="image/svg+xml" href="/logo.svg">
		<link rel="mask-icon" href="/mask.svg">
		</head><body><link rel="icon" href="/late.png"></body></html>`
	got := iconLinks(strings.NewReader(page))
	want := []string{"/logo.svg", "/favicon-32.png", "/favicon-16.png", "/apple.png"}
	if !slices.Equal(got, want) {
		t.Fatalf("iconLinks = %q, want %q", got, want)
	}
}

func TestDataIcon(t *testing.T) {
	pngData := testPNG(t, color.White)
	if icon := dataIcon("data:image/png;base64," + base64.StdEncoding.EncodeToString(pngData)); icon == nil || icon.ext != ".png" {
		t.Fatalf("base64 PNG = %+v", icon)
	}
	if icon := dataIcon(`data:image/svg+xml,%3Csvg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 1 1"%3E%3C/svg%3E`); icon == nil || icon.ext != ".svg" {
		t.Fatalf("percent-encoded SVG = %+v", icon)
	}
	if icon := dataIcon("data:text/html,<script>alert(1)</script>"); icon != nil {
		t.Fatal("accepted HTML as an icon")
	}
}

func TestFetchServiceIcon(t *testing.T) {
	pngData := testPNG(t, color.Black)
	ico := append([]byte{0, 0, 1, 0, 1, 0}, bytes.Repeat([]byte{0}, 64)...)
	var page string
	var homeStatus int
	client := iconServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			if homeStatus == http.StatusFound {
				http.Redirect(w, r, "https://elsewhere.example.net/", http.StatusFound)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(homeStatus)
			_, _ = io.WriteString(w, page)
		case "/static/icon.png":
			_, _ = w.Write(pngData)
		case "/favicon.ico":
			_, _ = w.Write(ico)
		case "/missing.png":
			// A single-page app answers every path with its HTML.
			w.Header().Set("Content-Type", "image/png")
			_, _ = io.WriteString(w, "<!doctype html><html></html>")
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()

	homeStatus = 200
	page = `<head><link rel="icon" href="https://cdn.example.net/icon.png"><link rel="icon" href="/missing.png"><link rel="icon" href="static/icon.png"></head>`
	icon, err := fetchServiceIcon(ctx, client, []string{"hello.erin.apps.test"})
	if err != nil || icon == nil || !bytes.Equal(icon.data, pngData) || icon.ext != ".png" {
		t.Fatalf("declared icon = %+v, %v", icon, err)
	}

	page = `<head><title>No icon</title></head>`
	icon, err = fetchServiceIcon(ctx, client, []string{"hello.erin.apps.test"})
	if err != nil || icon == nil || icon.ext != ".ico" {
		t.Fatalf("favicon.ico fallback = %+v, %v", icon, err)
	}

	// A home page that redirects off the service still gets /favicon.ico from the service.
	homeStatus = http.StatusFound
	icon, err = fetchServiceIcon(ctx, client, []string{"hello.erin.apps.test"})
	if err != nil || icon == nil || icon.ext != ".ico" {
		t.Fatalf("off-host redirect = %+v, %v", icon, err)
	}

	homeStatus = http.StatusBadGateway
	if _, err := fetchServiceIcon(ctx, client, []string{"hello.erin.apps.test"}); !errors.Is(err, errIconUnreachable) {
		t.Fatalf("502 home page = %v, want unreachable", err)
	}
}

// A service that redirects its platform hostname to its own custom domain has its icon read
// there; a redirect anywhere else is not followed.
func TestFetchServiceIconFollowsOwnDomain(t *testing.T) {
	pngData := testPNG(t, color.Black)
	var asked []string
	client := iconServer(t, func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Host+r.URL.Path)
		switch r.Host {
		case "vault.erin.apps.test":
			http.Redirect(w, r, "https://vault.example.com"+r.URL.Path, http.StatusPermanentRedirect)
		case "vault.example.com":
			if r.URL.Path == "/" {
				_, _ = io.WriteString(w, `<head><link rel="icon" type="image/png" sizes="32x32" href="images/favicon-32x32.png"/></head>`)
				return
			}
			if r.URL.Path == "/images/favicon-32x32.png" {
				_, _ = w.Write(pngData)
				return
			}
			http.NotFound(w, r)
		default:
			t.Errorf("asked a host outside the service: %s", r.Host)
			http.NotFound(w, r)
		}
	})
	icon, err := fetchServiceIcon(context.Background(), client, []string{"vault.erin.apps.test", "vault.example.com"})
	if err != nil || icon == nil || !bytes.Equal(icon.data, pngData) {
		t.Fatalf("own domain: %+v, %v (asked %q)", icon, err, asked)
	}

	// Without the domain among the service's hosts, the redirect stops at the platform hostname.
	asked = nil
	icon, err = fetchServiceIcon(context.Background(), client, []string{"vault.erin.apps.test"})
	if err != nil || icon != nil {
		t.Fatalf("foreign domain: %+v, %v", icon, err)
	}
	for _, a := range asked {
		if !strings.HasPrefix(a, "vault.erin.apps.test/") {
			t.Fatalf("followed a redirect off the service: %q", asked)
		}
	}
}

func TestServiceFaviconOnDemand(t *testing.T) {
	app := newApp(t)
	p := &Platform{app: app}
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.test"})
	svc, rel, _ := deployFixture(t, app, 1)
	pngData := testPNG(t, color.White)
	var hosts []string
	var down bool
	icon := pngData
	p.favicons.client = iconServer(t, func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/" {
			_, _ = io.WriteString(w, `<html><head><link rel="icon" href="/icon.png"></head></html>`)
			return
		}
		_, _ = w.Write(icon)
	})
	ctx := context.Background()
	now := time.Now()
	load := func() *core.Record {
		t.Helper()
		s, err := app.FindRecordById("services", svc.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	// Nothing is fetched before the service has a release.
	if key, err := p.favicon(ctx, load(), now); key != "" || err != nil || len(hosts) != 0 {
		t.Fatalf("before a release: %q, %v, hosts %q", key, err, hosts)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	before := load()
	rev := revision(t, app)

	key, err := p.favicon(ctx, before, now)
	if err != nil || key == "" || len(hosts) == 0 || hosts[0] != "hello.erin.apps.test" {
		t.Fatalf("first fetch: %q, %v, hosts %q", key, err, hosts)
	}
	after := load()
	if after.GetString("favicon") == "" || after.GetDateTime("favicon_fetched_at").IsZero() {
		t.Fatalf("not stored: %v", after.FieldsData())
	}
	if !after.GetDateTime("updated").Time().Equal(before.GetDateTime("updated").Time()) || revision(t, app) != rev {
		t.Fatal("storing the favicon changed the service's updated time or the config revision")
	}
	fsys, _ := app.NewFilesystem()
	defer fsys.Close()
	if ok, _ := fsys.Exists(key); !ok {
		t.Fatalf("file %s not stored", key)
	}

	// Served from storage for a day.
	hosts = nil
	if again, _ := p.favicon(ctx, after, now.Add(23*time.Hour)); again != key || len(hosts) != 0 {
		t.Fatalf("within a day: %q, hosts %q", again, hosts)
	}

	// An unreachable service keeps its favicon, and isn't asked again right away.
	down = true
	stale := now.Add(25 * time.Hour)
	if again, err := p.favicon(ctx, after, stale); again != key || err != nil || len(hosts) == 0 {
		t.Fatalf("unreachable: %q, %v, hosts %q", again, err, hosts)
	}
	hosts = nil
	if _, _ = p.favicon(ctx, load(), stale.Add(time.Minute)); len(hosts) != 0 {
		t.Fatalf("retried too soon: %q", hosts)
	}

	// A changed icon replaces the old file.
	down = false
	icon = testPNG(t, color.Black)
	changed, err := p.favicon(ctx, load(), stale.Add(serviceFaviconRetry))
	if err != nil || changed == key || changed == "" {
		t.Fatalf("changed icon: %q, %v", changed, err)
	}
	if ok, _ := fsys.Exists(key); ok {
		t.Fatal("old favicon file left behind")
	}
}

func TestServiceFaviconEndpoint(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	newUser(t, app, "mallory")
	pngData := testPNG(t, color.White)
	// A favicon fetched just now is served without asking the service.
	fsys, _ := app.NewFilesystem()
	if err := fsys.Upload(pngData, svc.BaseFilesPath()+"/favicon_test.png"); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	fetched, _ := types.ParseDateTime(time.Now())
	if _, err := app.DB().Update("services", dbx.Params{"favicon": "favicon_test.png", "favicon_fetched_at": fetched.String()}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	owner, outsider := userToken(t, app, "erin"), userToken(t, app, "mallory")
	url := "/api/services/" + svc.Id + "/favicon"
	reuse := func(testing.TB) *tests.TestApp { return app }
	for _, s := range []tests.ApiScenario{
		{Name: "a reader gets the favicon", Method: http.MethodGet, URL: url, Headers: map[string]string{"Authorization": owner}, ExpectedStatus: 200, ExpectedContent: []string{string(pngData[1:4])}},
		{Name: "an outsider can't", Method: http.MethodGet, URL: url, Headers: map[string]string{"Authorization": outsider}, ExpectedStatus: 404, ExpectedContent: []string{`"data":{}`}},
		{Name: "nor can a guest", Method: http.MethodGet, URL: url, ExpectedStatus: 401, ExpectedContent: []string{`"data":{}`}},
	} {
		s.TestAppFactory = reuse
		s.DisableTestAppCleanup = true
		s.Test(t)
	}

	run := func(s tests.ApiScenario) {
		t.Helper()
		s.Method, s.URL, s.Headers = http.MethodGet, url, map[string]string{"Authorization": owner}
		s.TestAppFactory, s.DisableTestAppCleanup = reuse, true
		s.Test(t)
	}
	empty := func(t testing.TB, _ *tests.TestApp, res *http.Response) {
		if res.Header.Get("Content-Length") != "0" {
			t.Fatalf("Content-Length = %q, want an empty body", res.Header.Get("Content-Length"))
		}
	}

	// A site without an icon answers 200 with nothing, not an error.
	if _, err := app.DB().Update("services", dbx.Params{"favicon": ""}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	run(tests.ApiScenario{Name: "no favicon is an empty 200", ExpectedStatus: 200, NotExpectedContent: []string{`"data"`}, AfterTestFunc: empty})

	// An application service has its runtime's icon, scaled down, whatever its site has.
	rt, _ := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if _, err := app.DB().Update("runtimes", dbx.Params{"application": true}, dbx.HashExp{"id": rt.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	run(tests.ApiScenario{Name: "an application without a runtime icon is an empty 200", ExpectedStatus: 200, NotExpectedContent: []string{`"data"`}, AfterTestFunc: empty})
	big := image.NewRGBA(image.Rect(0, 0, 256, 128))
	var buf bytes.Buffer
	if err := png.Encode(&buf, big); err != nil {
		t.Fatal(err)
	}
	fsys, _ = app.NewFilesystem()
	if err := fsys.Upload(buf.Bytes(), rt.BaseFilesPath()+"/runtime_icon.png"); err != nil {
		t.Fatal(err)
	}
	fsys.Close()
	if _, err := app.DB().Update("runtimes", dbx.Params{"icon": "runtime_icon.png"}, dbx.HashExp{"id": rt.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	run(tests.ApiScenario{Name: "an application gets its runtime's icon", ExpectedStatus: 200, ExpectedContent: []string{"PNG"},
		AfterTestFunc: func(t testing.TB, _ *tests.TestApp, res *http.Response) {
			if res.Header.Get("Content-Type") != "image/png" || res.Header.Get("Content-Length") == "0" {
				t.Fatalf("headers = %v", res.Header)
			}
		}})

	// Hidden from the services collection API.
	rec, _ := app.FindRecordById("services", svc.Id)
	raw, _ := rec.MarshalJSON()
	if strings.Contains(string(raw), "favicon") {
		t.Fatalf("favicon fields exposed: %s", raw)
	}
}

func TestScaleFavicon(t *testing.T) {
	encode := func(w, h int) []byte {
		var buf bytes.Buffer
		if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	icon, err := scaleFavicon(encode(512, 256))
	if err != nil || icon == nil || icon.ext != ".png" {
		t.Fatalf("large PNG = %+v, %v", icon, err)
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(icon.data))
	if err != nil || cfg.Width != faviconSize || cfg.Height != faviconSize/2 {
		t.Fatalf("scaled to %dx%d, %v", cfg.Width, cfg.Height, err)
	}
	small := encode(32, 32)
	if icon, _ := scaleFavicon(small); icon == nil || !bytes.Equal(icon.data, small) {
		t.Fatal("a small PNG was re-encoded")
	}
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 512 512"></svg>`)
	if icon, _ := scaleFavicon(svg); icon == nil || icon.ext != ".svg" || !bytes.Equal(icon.data, svg) {
		t.Fatalf("SVG = %+v", icon)
	}
	if icon, _ := scaleFavicon([]byte("not an image")); icon != nil {
		t.Fatal("accepted text")
	}
}

func TestServiceIconHostsIncludeActiveDomains(t *testing.T) {
	app, svc, d := domainFixture(t)
	host := serviceHost("hello", "erin", "apps.example.com")
	if got := serviceIconHosts(app, svc, host); !slices.Equal(got, []string{host}) {
		t.Fatalf("unverified domain included: %q", got)
	}
	if err := saveDomainDNS(app, d.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if !domainActive(app, d) {
		t.Fatal("fixture domain not active")
	}
	if got := serviceIconHosts(app, svc, host); !slices.Equal(got, []string{host, "app.customer.com"}) {
		t.Fatalf("hosts = %q", got)
	}
}
