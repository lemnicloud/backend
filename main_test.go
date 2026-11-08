package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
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
