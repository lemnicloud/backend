package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
)

func TestWebsiteNotFound(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "404.html"), []byte("<!doctype html><h1>Page not found</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/unknown", "/deep/missing/page", "/api/missing", "/api", "/_/missing"} {
		t.Run(path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			e := &core.RequestEvent{Event: router.Event{Request: httptest.NewRequest(http.MethodGet, path, nil), Response: rec}}
			err := serveWebsiteNotFound(e, dir)
			if strings.HasPrefix(path, "/api") || strings.HasPrefix(path, "/_/") {
				if err == nil || rec.Body.Len() != 0 {
					t.Fatal("API/admin miss should remain a router error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Body.String(), "Page not found") {
				t.Fatalf("unexpected 404 response: %d %s %s", rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
}

func TestServeRootStaticFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "404.html"), []byte("<!doctype html><h1>Page not found</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"social-card.png", "favicon.svg", "favicon.ico", "favicon.png", "apple-touch-icon.png", "icon-512x512.png"} {
		payload := []byte(name + "-bytes")
		if err := os.WriteFile(filepath.Join(dir, name), payload, 0600); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		e := &core.RequestEvent{Event: router.Event{Request: httptest.NewRequest(http.MethodGet, "/"+name, nil), Response: rec}}
		if err := serveConsoleStaticFile(e, dir, name); err != nil {
			t.Fatal(err)
		}
		if rec.Code != http.StatusOK || rec.Body.String() != string(payload) {
			t.Fatalf("%s: expected the file bytes, got %d %s %s", name, rec.Code, rec.Header(), rec.Body.String())
		}
	}

	missing := t.TempDir()
	if err := os.WriteFile(filepath.Join(missing, "404.html"), []byte("<!doctype html><h1>Page not found</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e := &core.RequestEvent{Event: router.Event{Request: httptest.NewRequest(http.MethodGet, "/favicon.svg", nil), Response: rec}}
	if err := serveConsoleStaticFile(e, missing, "favicon.svg"); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Page not found") {
		t.Fatalf("missing root icon should be a website 404, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestServeConsolePage(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "404.html"), []byte("<!doctype html><h1>Page not found</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "privacy.html"), []byte("<!doctype html><h1>Privacy Policy</h1>"), 0600); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	e := &core.RequestEvent{Event: router.Event{Request: httptest.NewRequest(http.MethodGet, "/privacy", nil), Response: rec}}
	if err := serveConsolePage(e, dir, "privacy.html"); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Type"), "text/html") || !strings.Contains(rec.Body.String(), "Privacy Policy") {
		t.Fatalf("unexpected page response: %d %s %s", rec.Code, rec.Header(), rec.Body.String())
	}

	rec = httptest.NewRecorder()
	e = &core.RequestEvent{Event: router.Event{Request: httptest.NewRequest(http.MethodGet, "/tos", nil), Response: rec}}
	if err := serveConsolePage(e, dir, "tos.html"); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "Page not found") {
		t.Fatalf("a page missing from the build should be a website 404, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestLegalPageRoutes(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{"404.html": "Page not found", "privacy.html": "Privacy Policy", "tos.html": "Terms of Service"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("<!doctype html><h1>"+body+"</h1>"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	r := router.NewRouter(func(w http.ResponseWriter, req *http.Request) (*core.RequestEvent, router.EventCleanupFunc) {
		return &core.RequestEvent{Event: router.Event{Response: w, Request: req}}, nil
	})
	bindLegalPages(r, dir)
	r.GET("/{path...}", func(e *core.RequestEvent) error { return serveWebsiteNotFound(e, dir) })
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path, location, body string
		code                 int
	}{
		{"/privacy", "", "Privacy Policy", http.StatusOK},
		{"/tos", "", "Terms of Service", http.StatusOK},
		{"/privacy/", "/privacy", "", http.StatusMovedPermanently},
		{"/tos/", "/tos", "", http.StatusMovedPermanently},
		{"/privacy/extra", "", "Page not found", http.StatusNotFound},
	} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.path, nil))
		if rec.Code != c.code || rec.Header().Get("Location") != c.location || !strings.Contains(rec.Body.String(), c.body) {
			t.Fatalf("%s: got %d %q %s", c.path, rec.Code, rec.Header().Get("Location"), rec.Body.String())
		}
	}
}

func TestAPIReferenceRoutes(t *testing.T) {
	dir := t.TempDir()
	assets := filepath.Join(dir, "api-reference")
	if err := os.Mkdir(assets, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assets, "index.html"), []byte("<!doctype html><h1>angelbase API</h1>"), 0600); err != nil {
		t.Fatal(err)
	}
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	bindAPIReference(r, dir)
	r.GET("/{path...}", func(e *core.RequestEvent) error { return serveWebsiteNotFound(e, dir) })
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path, contentType, body, location string
		status                            int
	}{
		{"/api/", "text/html", "angelbase API", "", http.StatusOK},
		{"/api", "", "", "/api/", http.StatusMovedPermanently},
		{"/api/openapi.json", "application/json", `"operationId":"requestDeploy"`, "", http.StatusOK},
		{"/api/health", "application/json", "API is healthy.", "", http.StatusOK},
		{"/api/collections/unknown/records", "application/json", `"status":404`, "", http.StatusNotFound},
		{"/api/unknown", "application/json", `"status":404`, "", http.StatusNotFound},
	} {
		t.Run(tc.path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tc.path, nil))
			if rec.Code != tc.status || rec.Header().Get("Location") != tc.location ||
				!strings.HasPrefix(rec.Header().Get("Content-Type"), tc.contentType) || !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("got %d, headers %v, body %q", rec.Code, rec.Header(), rec.Body.String())
			}
		})
	}
	// The page comes from the console build; the spec is embedded in the backend.
	if err := os.Remove(filepath.Join(assets, "index.html")); err != nil {
		t.Fatal(err)
	}
	for path, status := range map[string]int{"/api/": http.StatusNotFound, "/api/openapi.json": http.StatusOK} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != status || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("without the console page %s: got %d, headers %v", path, rec.Code, rec.Header())
		}
	}
}
