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

	"github.com/pocketbase/dbx"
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
	icon, err := fetchServiceIcon(ctx, client, "hello.erin.apps.test")
	if err != nil || icon == nil || !bytes.Equal(icon.data, pngData) || icon.ext != ".png" {
		t.Fatalf("declared icon = %+v, %v", icon, err)
	}

	page = `<head><title>No icon</title></head>`
	icon, err = fetchServiceIcon(ctx, client, "hello.erin.apps.test")
	if err != nil || icon == nil || icon.ext != ".ico" {
		t.Fatalf("favicon.ico fallback = %+v, %v", icon, err)
	}

	// A home page that redirects off the service still gets /favicon.ico from the service.
	homeStatus = http.StatusFound
	icon, err = fetchServiceIcon(ctx, client, "hello.erin.apps.test")
	if err != nil || icon == nil || icon.ext != ".ico" {
		t.Fatalf("off-host redirect = %+v, %v", icon, err)
	}

	homeStatus = http.StatusBadGateway
	if _, err := fetchServiceIcon(ctx, client, "hello.erin.apps.test"); !errors.Is(err, errIconUnreachable) {
		t.Fatalf("502 home page = %v, want unreachable", err)
	}
}

func TestRefreshServiceIcons(t *testing.T) {
	app := newApp(t)
	p := &Platform{app: app}
	mustCreate(t, app, "platform_config", map[string]any{"key": "services.domain", "scope": "global", "value": "apps.test"})
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	pngData := testPNG(t, color.White)
	var hosts []string
	var down bool
	client := iconServer(t, func(w http.ResponseWriter, r *http.Request) {
		hosts = append(hosts, r.Host)
		if down {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.URL.Path == "/" {
			_, _ = io.WriteString(w, `<html><head><link rel="icon" href="/icon.png"></head></html>`)
			return
		}
		_, _ = w.Write(pngData)
	})
	now := time.Now()

	// No running cell yet: nothing is fetched.
	p.refreshServiceIcons(context.Background(), client, now)
	if len(hosts) != 0 {
		t.Fatalf("fetched before a cell ran: %q", hosts)
	}
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	setCellState(t, app, cells[0], "running", "100.96.1.3")

	p.refreshServiceIcons(context.Background(), client, now)
	if len(hosts) == 0 || hosts[0] != "hello.erin.apps.test" {
		t.Fatalf("hosts = %q", hosts)
	}
	rec, err := app.FindFirstRecordByData("service_icons", "service", svc.Id)
	if err != nil || rec.GetString("icon") == "" || rec.GetString("release") != rel.Id {
		t.Fatalf("icon record = %v, %v", rec, err)
	}
	stored := rec.GetString("icon")

	// Not due again until the refresh interval, and an unchanged icon keeps its file.
	hosts = nil
	p.refreshServiceIcons(context.Background(), client, now.Add(time.Hour))
	if len(hosts) != 0 {
		t.Fatalf("checked again too soon: %q", hosts)
	}
	p.refreshServiceIcons(context.Background(), client, now.Add(serviceIconRefresh))
	rec, _ = app.FindRecordById("service_icons", rec.Id)
	if len(hosts) == 0 || rec.GetString("icon") != stored {
		t.Fatalf("refresh: hosts %q, icon %q, want %q", hosts, rec.GetString("icon"), stored)
	}

	// An unreachable service keeps its icon and is retried later.
	down = true
	hosts = nil
	later := now.Add(2 * serviceIconRefresh)
	p.refreshServiceIcons(context.Background(), client, later)
	rec, _ = app.FindRecordById("service_icons", rec.Id)
	if len(hosts) == 0 || rec.GetString("icon") != stored || rec.GetString("release") != "" {
		t.Fatalf("unreachable: hosts %q, record %v", hosts, rec.FieldsData())
	}
	hosts = nil
	p.refreshServiceIcons(context.Background(), client, later.Add(serviceIconRetry/2))
	if len(hosts) != 0 {
		t.Fatalf("retried too soon: %q", hosts)
	}
	p.refreshServiceIcons(context.Background(), client, later.Add(serviceIconRetry))
	if len(hosts) == 0 {
		t.Fatal("did not retry")
	}
}

func TestServiceIconsReadableByNamespace(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	col, _ := app.FindCollectionByNameOrId("service_icons")
	if col.ListRule == nil || *col.ListRule != `namespace.readers.id ?= @request.auth.id` || col.CreateRule != nil || col.UpdateRule != nil || col.DeleteRule != nil {
		t.Fatalf("rules: list %v create %v update %v delete %v", col.ListRule, col.CreateRule, col.UpdateRule, col.DeleteRule)
	}
	// Deleting the service removes its icon.
	rec := mustCreate(t, app, "service_icons", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace")})
	if err := app.Delete(svc); err != nil {
		t.Fatal(err)
	}
	if _, err := app.FindRecordById("service_icons", rec.Id); err == nil {
		t.Fatal("icon outlived its service")
	}
}
