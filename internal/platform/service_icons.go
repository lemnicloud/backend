package platform

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/gabriel-vasile/mimetype"
	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/filesystem"
	"golang.org/x/net/html"
)

// A web service's icon is the one its own site declares: a <link rel="icon"> on its home page,
// or /favicon.ico. The backend asks the local edge for the service's platform hostname, so the
// service's own address is the only place it reaches, and an icon on another host is skipped.

const (
	serviceIconMaxBytes = 256 << 10
	serviceIconPageMax  = 512 << 10
	// How often a service's icon is checked again, and how soon after a check that failed.
	serviceIconRefresh = 12 * time.Hour
	serviceIconRetry   = 30 * time.Minute
	serviceIconTick    = 2 * time.Minute
	// Candidates tried from a page before /favicon.ico.
	serviceIconCandidates = 4
)

// Types the service_icons collection accepts, with the file extension each is stored under.
var serviceIconTypes = map[string]string{
	"image/png":                ".png",
	"image/x-icon":             ".ico",
	"image/vnd.microsoft.icon": ".ico",
	"image/svg+xml":            ".svg",
	"image/gif":                ".gif",
	"image/jpeg":               ".jpg",
	"image/webp":               ".webp",
}

// errIconUnreachable is a check that couldn't reach the service. Its stored icon is kept.
var errIconUnreachable = errors.New("service unreachable")

type serviceIcon struct {
	data []byte
	ext  string
}

// localEdgeClient sends every request to the edge on this host, whatever the URL's host.
func localEdgeClient() *http.Client {
	return serviceIconClient(&http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", "127.0.0.1:443")
		},
		MaxIdleConnsPerHost: 1,
	})
}

func serviceIconClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 {
			return http.ErrUseLastResponse
		}
		// Redirects stay on the service: /, /index.html, a trailing slash.
		if req.URL.Scheme != "https" || !strings.EqualFold(req.URL.Hostname(), via[0].URL.Hostname()) {
			return http.ErrUseLastResponse
		}
		return nil
	}}
}

// fetchServiceIcon finds host's icon. A nil icon with a nil error means the site has none.
func fetchServiceIcon(ctx context.Context, client *http.Client, host string) (*serviceIcon, error) {
	page := &url.URL{Scheme: "https", Host: host, Path: "/"}
	res, err := iconGet(ctx, client, page.String(), "text/html")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIconUnreachable, err)
	}
	body, _ := io.ReadAll(io.LimitReader(res.Body, serviceIconPageMax))
	res.Body.Close()
	if res.StatusCode >= 500 {
		return nil, fmt.Errorf("%w: home page answered %d", errIconUnreachable, res.StatusCode)
	}
	var candidates []string
	if res.StatusCode == 200 && isHTML(res.Header.Get("Content-Type")) {
		candidates = iconLinks(bytes.NewReader(body))
	}
	base := res.Request.URL
	tried := 0
	for _, href := range candidates {
		if tried == serviceIconCandidates {
			break
		}
		if icon := dataIcon(href); icon != nil {
			return icon, nil
		}
		ref, err := url.Parse(href)
		if err != nil {
			continue
		}
		target := base.ResolveReference(ref)
		if target.Scheme != "https" || !strings.EqualFold(target.Hostname(), host) {
			continue
		}
		tried++
		if icon := fetchIconFile(ctx, client, target.String()); icon != nil {
			return icon, nil
		}
	}
	return fetchIconFile(ctx, client, "https://"+host+"/favicon.ico"), nil
}

func iconGet(ctx context.Context, client *http.Client, target, accept string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	req.Header.Set("User-Agent", "angelcloud-icon-fetcher")
	return client.Do(req)
}

func fetchIconFile(ctx context.Context, client *http.Client, target string) *serviceIcon {
	res, err := iconGet(ctx, client, target, "image/*")
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, serviceIconMaxBytes+1))
	if err != nil {
		return nil
	}
	return iconFromBytes(data)
}

// iconFromBytes keeps data only when it is an image of an accepted type, judged by its
// content: a server's Content-Type for a missing icon is often an HTML error page.
func iconFromBytes(data []byte) *serviceIcon {
	if len(data) == 0 || len(data) > serviceIconMaxBytes {
		return nil
	}
	ext, ok := serviceIconTypes[mimetype.Detect(data).String()]
	if !ok {
		return nil
	}
	return &serviceIcon{data: data, ext: ext}
}

// dataIcon decodes an icon given inline as a data: URL, or returns nil.
func dataIcon(href string) *serviceIcon {
	rest, ok := strings.CutPrefix(strings.TrimSpace(href), "data:")
	if !ok {
		return nil
	}
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok || len(payload) > serviceIconMaxBytes*2 {
		return nil
	}
	var data []byte
	if strings.HasSuffix(strings.ToLower(meta), ";base64") {
		decoded, err := base64.StdEncoding.DecodeString(payload)
		if err != nil {
			return nil
		}
		data = decoded
	} else {
		decoded, err := url.PathUnescape(payload)
		if err != nil {
			return nil
		}
		data = []byte(decoded)
	}
	return iconFromBytes(data)
}

func isHTML(contentType string) bool {
	media, _, err := mime.ParseMediaType(contentType)
	return err == nil && (media == "text/html" || media == "application/xhtml+xml")
}

// iconLinks lists a page's icon links, best first: rel="icon" (including "shortcut icon"),
// then apple-touch-icon. Within each, an SVG first, then the largest declared size.
func iconLinks(page io.Reader) []string {
	type link struct {
		href string
		rank int
		size int
	}
	var links []link
	z := html.NewTokenizer(page)
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			break
		}
		if tt != html.StartTagToken && tt != html.SelfClosingTagToken {
			continue
		}
		name, hasAttr := z.TagName()
		tag := string(name)
		if tag == "body" {
			break
		}
		if tag != "link" || !hasAttr {
			continue
		}
		var rel, href, typ, sizes string
		for {
			key, val, more := z.TagAttr()
			switch string(key) {
			case "rel":
				rel = strings.ToLower(string(val))
			case "href":
				href = string(val)
			case "type":
				typ = strings.ToLower(string(val))
			case "sizes":
				sizes = strings.ToLower(string(val))
			}
			if !more {
				break
			}
		}
		if href == "" {
			continue
		}
		rels := strings.Fields(rel)
		rank := -1
		switch {
		case slices.Contains(rels, "icon"):
			rank = 0
		case slices.Contains(rels, "apple-touch-icon"), slices.Contains(rels, "apple-touch-icon-precomposed"):
			rank = 2
		default:
			continue
		}
		size := largestIconSize(sizes)
		if typ == "image/svg+xml" || sizes == "any" || strings.HasSuffix(strings.ToLower(strings.SplitN(href, "?", 2)[0]), ".svg") {
			size = 1 << 20
		}
		links = append(links, link{href: href, rank: rank, size: size})
	}
	slices.SortStableFunc(links, func(a, b link) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return b.size - a.size
	})
	out := make([]string, 0, len(links))
	for _, l := range links {
		out = append(out, l.href)
	}
	return out
}

// largestIconSize reads sizes="16x16 32x32" as 32.
func largestIconSize(sizes string) int {
	best := 0
	for _, s := range strings.Fields(sizes) {
		var w, h int
		if _, err := fmt.Sscanf(s, "%dx%d", &w, &h); err == nil && w > best {
			best = w
		}
	}
	return best
}

func (p *Platform) runServiceIcons(ctx context.Context) {
	client := localEdgeClient()
	timer := time.NewTimer(30 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		p.refreshServiceIcons(ctx, client, time.Now())
		timer.Reset(serviceIconTick)
	}
}

// refreshServiceIcons checks the icon of every web service with a running cell of its current
// release that is due: never checked, on a new release, or not checked for serviceIconRefresh.
func (p *Platform) refreshServiceIcons(ctx context.Context, client *http.Client, now time.Time) {
	domain := configString(p.app, "services.domain")
	if domain == "" {
		return
	}
	services, err := p.app.FindAllRecords("services", dbx.HashExp{"type": "web"}, dbx.Not(dbx.HashExp{"release": ""}), dbx.Not(dbx.HashExp{"desired_state": "stopped"}))
	if err != nil {
		p.app.Logger().Error("listing services for icons", "error", err)
		return
	}
	slugs := map[string]string{}
	for _, svc := range services {
		if ctx.Err() != nil {
			return
		}
		existing, _ := p.app.FindFirstRecordByData("service_icons", "service", svc.Id)
		if !serviceIconDue(existing, svc.GetString("release"), now) || !serviceRunningRelease(p.app, svc) {
			continue
		}
		nsID := svc.GetString("namespace")
		slug, ok := slugs[nsID]
		if !ok {
			if ns, err := p.app.FindRecordById("namespaces", nsID); err == nil {
				slug = ns.GetString("slug")
			}
			slugs[nsID] = slug
		}
		if slug == "" {
			continue
		}
		icon, err := fetchServiceIcon(ctx, client, serviceHost(svc.GetString("name"), slug, domain))
		if err := p.saveServiceIcon(svc, existing, icon, err, now); err != nil && ctx.Err() == nil {
			p.app.Logger().Warn("saving service icon", "service", svc.Id, "error", err)
		}
	}
}

func serviceIconDue(existing *core.Record, release string, now time.Time) bool {
	if existing == nil {
		return true
	}
	since := now.Sub(existing.GetDateTime("checked_at").Time())
	checked := existing.GetString("release")
	// A failed check leaves no release, so it waits serviceIconRetry. A deploy after a
	// successful one is checked on the next pass.
	return since >= serviceIconRefresh || checked != release && (checked != "" || since >= serviceIconRetry)
}

func serviceRunningRelease(app core.App, svc *core.Record) bool {
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "release": svc.GetString("release"), "desired_state": "running", "actual_state": "running"})
	return err == nil && len(cells) > 0
}

// saveServiceIcon records a check. A check that couldn't reach the service keeps the stored
// icon and is retried after serviceIconRetry; one that found no icon clears it.
func (p *Platform) saveServiceIcon(svc, rec *core.Record, icon *serviceIcon, fetchErr error, now time.Time) error {
	if rec == nil {
		col, err := p.app.FindCollectionByNameOrId("service_icons")
		if err != nil {
			return err
		}
		rec = core.NewRecord(col)
		rec.Set("service", svc.Id)
		rec.Set("namespace", svc.GetString("namespace"))
	}
	rec.Set("checked_at", now)
	if fetchErr != nil {
		rec.Set("release", "")
		if err := p.app.Save(rec); err != nil {
			return err
		}
		if errors.Is(fetchErr, errIconUnreachable) {
			return nil
		}
		return fetchErr
	}
	rec.Set("release", svc.GetString("release"))
	switch {
	case icon == nil:
		rec.Set("icon", "")
		rec.Set("digest", "")
	default:
		sum := sha256.Sum256(icon.data)
		digest := hex.EncodeToString(sum[:])
		if digest != rec.GetString("digest") || rec.GetString("icon") == "" {
			file, err := filesystem.NewFileFromBytes(icon.data, "icon"+icon.ext)
			if err != nil {
				return err
			}
			rec.Set("icon", file)
			rec.Set("digest", digest)
		}
	}
	return p.app.Save(rec)
}
