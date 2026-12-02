package main

import (
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"

	"angelcloud/backend/internal/platform"
)

// The docs build (user-docs) writes a Markdown copy of every page beside its HTML: /docs/mcp/
// is /docs/mcp.md and /docs/ is /docs/index.md. It also writes llms.txt and llms-full.txt
// (https://llmstxt.org/). Caddy serves the HTML under /docs/ and sends .md requests, and
// /docs/ requests that ask for Markdown, here.

const (
	markdownType = "text/markdown; charset=utf-8"
	llmsTextType = "text/plain; charset=utf-8"
)

// llmsLink advertises the site's description for agents on the landing page.
const llmsLink = `</llms.txt>; rel="describedby"; type="text/plain"`

// defaultDocsDir is the docs build beside the console build: www/docs next to www/console.
func defaultDocsDir(consoleDir string) string {
	if consoleDir == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Clean(consoleDir)), "docs")
}

// bindAgentDocs serves llms.txt and llms-full.txt at the site root, and the docs' Markdown
// copies under /docs/. Without a docs build these are website 404s.
func bindAgentDocs(r *router.Router[*core.RequestEvent], consoleDir, docsDir string) {
	for _, name := range []string{"llms.txt", "llms-full.txt"} {
		file := name
		r.GET("/"+file, func(e *core.RequestEvent) error {
			return serveDocsFile(e, consoleDir, docsDir, file, llmsTextType)
		})
	}
	r.GET("/docs.md", func(e *core.RequestEvent) error {
		return serveDocsFile(e, consoleDir, docsDir, "index.md", markdownType)
	})
	r.GET("/docs/{path...}", func(e *core.RequestEvent) error {
		return serveDocsPath(e, consoleDir, docsDir)
	})
}

// serveRoot sends llms.txt as Markdown to clients that ask for Markdown at /, and the landing
// page to everyone else.
func serveRoot(e *core.RequestEvent, consoleDir, docsDir string) error {
	e.Response.Header().Add("Vary", "Accept")
	e.Response.Header().Add("Link", llmsLink)
	if prefersMarkdown(e.Request.Header.Get("Accept")) {
		if file, ok := docsFile(docsDir, "llms.txt"); ok {
			return sendFile(e, file, markdownType)
		}
	}
	return serveLanding(e, consoleDir)
}

// serveDocsPath sends a page's Markdown copy for /docs/<page>.md, or for /docs/<page>/ when
// Accept prefers Markdown. Other requests get the built HTML, as Caddy would serve it.
func serveDocsPath(e *core.RequestEvent, consoleDir, docsDir string) error {
	name := path.Clean("/" + e.Request.PathValue("path"))
	name = strings.TrimPrefix(name, "/")
	if strings.HasSuffix(name, ".md") {
		return serveDocsFile(e, consoleDir, docsDir, name, markdownType)
	}
	md := name + ".md"
	if name == "" || name == "." {
		md = "index.md"
	}
	e.Response.Header().Add("Vary", "Accept")
	if _, ok := docsFile(docsDir, md); ok {
		e.Response.Header().Add("Link", `</docs/`+md+`>; rel="alternate"; type="text/markdown"`)
		if prefersMarkdown(e.Request.Header.Get("Accept")) {
			return serveDocsFile(e, consoleDir, docsDir, md, markdownType)
		}
	}
	// Pages are directories with index.html; the canonical address ends in a slash.
	if name != "" && name != "." && !strings.HasSuffix(e.Request.URL.Path, "/") {
		if info, err := os.Stat(filepath.Join(docsDir, filepath.FromSlash(name))); err == nil && info.IsDir() {
			return e.Redirect(http.StatusMovedPermanently, e.Request.URL.Path+"/")
		}
	}
	page := name
	if page == "" || page == "." {
		page = "index.html"
	} else if info, err := os.Stat(filepath.Join(docsDir, filepath.FromSlash(page))); err == nil && info.IsDir() {
		page += "/index.html"
	}
	file, ok := docsFile(docsDir, page)
	if !ok {
		return serveDocsNotFound(e, consoleDir, docsDir)
	}
	http.ServeFile(e.Response, e.Request, file)
	return nil
}

// serveDocsFile sends one file of the docs build with the given type, or the docs 404.
func serveDocsFile(e *core.RequestEvent, consoleDir, docsDir, name, contentType string) error {
	file, ok := docsFile(docsDir, name)
	if !ok {
		return serveDocsNotFound(e, consoleDir, docsDir)
	}
	return sendFile(e, file, contentType)
}

func sendFile(e *core.RequestEvent, file, contentType string) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "no-cache")
	e.Response.Header().Set("X-Content-Type-Options", "nosniff")
	return e.Blob(http.StatusOK, contentType, raw)
}

// docsFile resolves a slash-separated name inside the docs build to a regular file.
func docsFile(docsDir, name string) (string, bool) {
	if docsDir == "" {
		return "", false
	}
	clean := path.Clean("/" + name)
	if clean == "/" || strings.Contains(clean, "\x00") {
		return "", false
	}
	full := filepath.Join(docsDir, filepath.FromSlash(strings.TrimPrefix(clean, "/")))
	rel, err := filepath.Rel(docsDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	info, err := os.Stat(full)
	if err != nil || !info.Mode().IsRegular() {
		return "", false
	}
	return full, true
}

// serveDocsNotFound sends the docs build's 404 page, or the website's.
func serveDocsNotFound(e *core.RequestEvent, consoleDir, docsDir string) error {
	if file, ok := docsFile(docsDir, "404.html"); ok {
		raw, err := os.ReadFile(file)
		if err == nil {
			e.Response.Header().Set("Cache-Control", "no-cache")
			return e.HTML(http.StatusNotFound, string(raw))
		}
	}
	return serveWebsiteNotFound(e, consoleDir)
}

// prefersMarkdown reports that Accept names text/markdown at least as highly as HTML. A
// browser's */* does not name Markdown, so browsers keep getting HTML.
func prefersMarkdown(accept string) bool {
	md := platform.AcceptQuality(accept, "text/markdown")
	if md == 0 {
		return false
	}
	return md >= platform.AcceptQuality(accept, "text/html") && md >= platform.AcceptQuality(accept, "application/xhtml+xml")
}
