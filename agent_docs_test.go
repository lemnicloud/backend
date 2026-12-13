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
)

const browserAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7"

func writeFiles(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAgentDocsRoutes(t *testing.T) {
	www := t.TempDir()
	consoleDir := filepath.Join(www, "console")
	docsDir := defaultDocsDir(consoleDir)
	if docsDir != filepath.Join(www, "docs") {
		t.Fatalf("default docs dir: %s", docsDir)
	}
	writeFiles(t, consoleDir, map[string]string{
		"404.html":     "<!doctype html><h1>Website not found</h1>",
		"landing.html": "<!doctype html><title>angelbase</title><h1>Landing</h1>",
	})
	writeFiles(t, docsDir, map[string]string{
		"404.html":                            "<!doctype html><h1>Docs page not found</h1>",
		"index.html":                          "<!doctype html><h1>Docs home</h1>",
		"index.md":                            "# Introduction\n\nSource: https://angelbase.ai.id/docs/\n",
		"mcp/index.html":                      "<!doctype html><h1>MCP html</h1>",
		"mcp.md":                              "# MCP\n\nSource: https://angelbase.ai.id/docs/mcp/\n",
		"get-started/first-deploy/index.html": "<!doctype html><h1>First deploy html</h1>",
		"get-started/first-deploy.md":         "# Deploy your first service\n",
		"llms.txt":                            "# angelbase\n\n> Runs your apps on FreeBSD.\n",
		"llms-full.txt":                       "# angelbase documentation\n\n## Contents\n",
	})

	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	r, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	r.GET("/{$}", func(e *core.RequestEvent) error { return serveRoot(e, consoleDir, docsDir) })
	bindAgentDocs(r, consoleDir, docsDir)
	r.GET("/{path...}", func(e *core.RequestEvent) error { return serveWebsiteNotFound(e, consoleDir) })
	mux, err := r.BuildMux()
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, path, accept      string
		status                  int
		contentType, body, vary string
		link, location          string
	}{
		{"llms.txt", "/llms.txt", "", 200, "text/plain; charset=utf-8", "# angelbase", "", "", ""},
		{"llms-full.txt", "/llms-full.txt", "*/*", 200, "text/plain; charset=utf-8", "# angelbase documentation", "", "", ""},
		{"page .md", "/docs/mcp.md", "", 200, "text/markdown; charset=utf-8", "# MCP", "", "", ""},
		{"nested .md", "/docs/get-started/first-deploy.md", browserAccept, 200, "text/markdown; charset=utf-8", "# Deploy your first service", "", "", ""},
		{"docs home .md", "/docs.md", "", 200, "text/markdown; charset=utf-8", "# Introduction", "", "", ""},
		{"index.md", "/docs/index.md", "", 200, "text/markdown; charset=utf-8", "# Introduction", "", "", ""},
		{"page asks Markdown", "/docs/mcp/", "text/markdown", 200, "text/markdown; charset=utf-8", "# MCP", "Accept", `</docs/mcp.md>; rel="alternate"; type="text/markdown"`, ""},
		{"page asks Markdown without slash", "/docs/mcp", "text/markdown, text/html;q=0.5", 200, "text/markdown; charset=utf-8", "# MCP", "Accept", "", ""},
		{"docs home asks Markdown", "/docs/", "text/markdown", 200, "text/markdown; charset=utf-8", "# Introduction", "Accept", `</docs/index.md>; rel="alternate"; type="text/markdown"`, ""},
		{"nested page asks Markdown", "/docs/get-started/first-deploy/", "text/markdown;q=0.9, text/plain;q=0.5", 200, "text/markdown; charset=utf-8", "# Deploy your first service", "Accept", "", ""},
		{"browser gets the page", "/docs/mcp/", browserAccept, 200, "text/html", "MCP html", "Accept", `</docs/mcp.md>; rel="alternate"; type="text/markdown"`, ""},
		{"HTML preferred over Markdown", "/docs/mcp/", "text/html, text/markdown;q=0.5", 200, "text/html", "MCP html", "Accept", "", ""},
		{"browser gets the docs home", "/docs/", browserAccept, 200, "text/html", "Docs home", "Accept", "", ""},
		{"page without slash redirects", "/docs/mcp", browserAccept, 301, "", "", "", "", "/docs/mcp/"},
		{"missing .md", "/docs/missing.md", "", 404, "text/html", "Docs page not found", "", "", ""},
		{"missing page asks Markdown", "/docs/missing/", "text/markdown", 404, "text/html", "Docs page not found", "", "", ""},
		{"root asks Markdown", "/", "text/markdown", 200, "text/markdown; charset=utf-8", "# angelbase", "Accept", llmsLink, ""},
		{"root asks Markdown over HTML", "/", "text/markdown, text/html;q=0.9, */*;q=0.1", 200, "text/markdown; charset=utf-8", "# angelbase", "Accept", "", ""},
		{"browser gets the landing page", "/", browserAccept, 200, "text/html", "<h1>Landing</h1>", "Accept", llmsLink, ""},
		{"no Accept gets the landing page", "/", "", 200, "text/html", "<h1>Landing</h1>", "Accept", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.accept != "" {
				req.Header.Set("Accept", tc.accept)
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)
			h := rec.Header()
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d; headers %v body %q", rec.Code, tc.status, h, rec.Body.String())
			}
			if tc.contentType != "" && !strings.HasPrefix(h.Get("Content-Type"), tc.contentType) {
				t.Fatalf("Content-Type %q, want %q", h.Get("Content-Type"), tc.contentType)
			}
			if !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("body %q, want %q", rec.Body.String(), tc.body)
			}
			if tc.vary != "" && !strings.Contains(strings.Join(h.Values("Vary"), ","), tc.vary) {
				t.Fatalf("Vary %v, want %s", h.Values("Vary"), tc.vary)
			}
			if tc.link != "" && !strings.Contains(strings.Join(h.Values("Link"), ","), tc.link) {
				t.Fatalf("Link %v, want %s", h.Values("Link"), tc.link)
			}
			if h.Get("Location") != tc.location {
				t.Fatalf("Location %q, want %q", h.Get("Location"), tc.location)
			}
		})
	}

	// Names can't leave the docs build, even before the router cleans the path.
	for _, name := range []string{"../console/landing.html", "/../../etc/passwd", "mcp/../../console/404.html", ""} {
		if file, ok := openBuildFile(docsDir, name); ok {
			file.Close()
			t.Fatalf("unexpectedly opened %q", name)
		}
	}
	if err := os.Symlink(consoleDir, filepath.Join(docsDir, "outside")); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/docs/outside/landing.html", nil))
	if rec.Code != http.StatusNotFound || strings.Contains(rec.Body.String(), "<h1>Landing</h1>") {
		t.Fatalf("unexpected response for external symlink: %d %q", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/llms-full.txt", nil))
	modified := rec.Header().Get("Last-Modified")
	if modified == "" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected document headers: %v", rec.Header())
	}
	conditional := httptest.NewRequest(http.MethodGet, "/llms-full.txt", nil)
	conditional.Header.Set("If-Modified-Since", modified)
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, conditional)
	if rec.Code != http.StatusNotModified || rec.Body.Len() != 0 {
		t.Fatalf("conditional request: %d, %d bytes", rec.Code, rec.Body.Len())
	}

	// Without a docs build, the agent files are website 404s and / is the landing page.
	if err := os.RemoveAll(docsDir); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"/llms.txt": "Website not found", "/docs/mcp.md": "Website not found"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("%s without docs: %d %q", path, rec.Code, rec.Body.String())
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/markdown")
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "<h1>Landing</h1>") {
		t.Fatalf("/ without docs should fall back to the landing page: %d %q", rec.Code, rec.Body.String())
	}
}

func TestPrefersMarkdown(t *testing.T) {
	for accept, want := range map[string]bool{
		"":                                   false,
		"*/*":                                false,
		browserAccept:                        false,
		"text/markdown":                      true,
		"text/markdown, text/plain;q=0.8":    true,
		"text/html, text/markdown":           true,
		"text/html;q=1, text/markdown;q=0.9": false,
		"text/markdown;q=0":                  false,
		"TEXT/MARKDOWN; charset=utf-8":       true,
	} {
		if got := prefersMarkdown(accept); got != want {
			t.Errorf("prefersMarkdown(%q) = %v, want %v", accept, got, want)
		}
	}
}
