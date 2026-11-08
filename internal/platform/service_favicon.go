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
	"image"
	"image/png"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/disintegration/imaging"
	"github.com/gabriel-vasile/mimetype"
	_ "golang.org/x/image/webp" // decodes WebP runtime icons
	"golang.org/x/net/html"
	"golang.org/x/sync/singleflight"
)

// A web service's icon is the one its own site declares: a <link rel="icon"> on its home page,
// or /favicon.ico. The backend asks the local edge for the service's platform hostname, so the
// service's own address is the only place it reaches, and an icon on another host is skipped.

const (
	serviceIconMaxBytes = 256 << 10
	serviceIconPageMax  = 512 << 10
	// How long a fetched favicon is served before it is fetched again, and how long after a fetch
	// that couldn't reach the service the next one waits.
	serviceFaviconAge   = 24 * time.Hour
	serviceFaviconRetry = 10 * time.Minute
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

// The Content-Type each stored extension is served with.
var faviconContentTypes = map[string]string{
	".png": "image/png", ".ico": "image/x-icon", ".svg": "image/svg+xml", ".gif": "image/gif", ".jpg": "image/jpeg", ".webp": "image/webp",
}

// errIconUnreachable is a check that couldn't reach the service. Its stored icon is kept.
var errIconUnreachable = errors.New("service unreachable")

type serviceIcon struct {
	data []byte
	ext  string
}

// localEdgeClient sends every request to the edge on this host, whatever the URL's host.
//
// It doesn't verify certificates. The connection never leaves this machine, so there is nothing to
// authenticate, and a custom domain behind a proxy often has a certificate only that proxy trusts
// (a Cloudflare Origin certificate, for one). Checking that HTTPS works is the domain probe's job.
func localEdgeClient() *http.Client {
	return serviceIconClient(&http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec // loopback only, see above
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", "127.0.0.1:443")
		},
		MaxIdleConnsPerHost: 1,
	})
}

func serviceIconClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

// fetchServiceIcon finds the icon of the service at hosts: its platform hostname first, then its
// active custom domains. Redirects and icon links are followed only among those hosts, so a
// service that redirects its platform hostname to its own domain still has its icon read there.
// A nil icon with a nil error means the site has none.
func fetchServiceIcon(ctx context.Context, edge *http.Client, hosts []string) (*serviceIcon, error) {
	ours := func(u *url.URL) bool {
		return u.Scheme == "https" && slices.ContainsFunc(hosts, func(h string) bool { return strings.EqualFold(u.Hostname(), h) })
	}
	client := *edge
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 3 || !ours(req.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	}
	page := &url.URL{Scheme: "https", Host: hosts[0], Path: "/"}
	res, err := iconGet(ctx, &client, page.String(), "text/html")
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
	// Where the home page ended up: relative links and /favicon.ico resolve against it.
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
		if !ours(target) {
			continue
		}
		tried++
		if icon := fetchIconFile(ctx, &client, target.String()); icon != nil {
			return icon, nil
		}
	}
	return fetchIconFile(ctx, &client, "https://"+base.Host+"/favicon.ico"), nil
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

// favicons dedupes concurrent fetches of one service's favicon and remembers fetches that
// couldn't reach their service, so a dashboard refresh doesn't fetch them again right away.
type favicons struct {
	client *http.Client // nil means the local edge
	group  singleflight.Group
	mu     sync.Mutex
	failed map[string]time.Time
	// Runtime icons at favicon size, by storage key.
	runtimes map[string]*serviceIcon
}

// serviceFavicon serves a service's icon to the namespace's readers. An application service has
// its runtime's icon, scaled down to faviconSize. A web service has the favicon of its own site,
// fetched again when the stored one is more than serviceFaviconAge old. A service with neither
// gets an empty 200, so the console's requests don't show up as errors.
func (p *Platform) serviceFavicon(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	e.Response.Header().Set("Cache-Control", "private, max-age=3600")
	if rt, err := e.App.FindRecordById("runtimes", svc.GetString("runtime")); err == nil && rt.GetBool("application") {
		icon, err := p.runtimeFavicon(e.App, rt)
		if err != nil {
			e.App.Logger().Warn("scaling runtime icon", "runtime", rt.Id, "error", err)
		}
		if icon == nil {
			return noFavicon(e)
		}
		return writeFavicon(e, icon)
	}
	key, err := p.favicon(e.Request.Context(), svc, time.Now())
	if err != nil {
		e.App.Logger().Warn("fetching service favicon", "service", svc.Id, "error", err)
	}
	if key == "" {
		return noFavicon(e)
	}
	fsys, err := e.App.NewFilesystem()
	if err != nil {
		return err
	}
	defer fsys.Close()
	if err := fsys.Serve(e.Response, e.Request, key, path.Base(key)); err != nil {
		return noFavicon(e)
	}
	return nil
}

// noFavicon is the answer for a service without an icon: 200 with an empty body.
func noFavicon(e *core.RequestEvent) error {
	e.Response.Header().Set("Content-Length", "0")
	e.Response.WriteHeader(http.StatusOK)
	return nil
}

func writeFavicon(e *core.RequestEvent, icon *serviceIcon) error {
	h := e.Response.Header()
	h.Set("Content-Type", faviconContentTypes[icon.ext])
	h.Set("Content-Length", strconv.Itoa(len(icon.data)))
	// An SVG opened on its own can't run scripts or load anything.
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; sandbox")
	h.Set("X-Content-Type-Options", "nosniff")
	e.Response.WriteHeader(http.StatusOK)
	_, err := e.Response.Write(icon.data)
	return err
}

// faviconSize is the largest side of a raster runtime icon served as a favicon: twice the size
// the console draws it, for high-density screens.
const faviconSize = 64

// runtimeFavicon is rt's icon at favicon size, or nil when it has none. An SVG is served as it is;
// a PNG or WebP larger than faviconSize is scaled down and served as PNG. Results are kept per
// icon file, and an uploaded icon gets a new file name.
func (p *Platform) runtimeFavicon(app core.App, rt *core.Record) (*serviceIcon, error) {
	name := rt.GetString("icon")
	if name == "" {
		return nil, nil
	}
	key := rt.BaseFilesPath() + "/" + name
	p.favicons.mu.Lock()
	cached, ok := p.favicons.runtimes[key]
	p.favicons.mu.Unlock()
	if ok {
		return cached, nil
	}
	fsys, err := app.NewFilesystem()
	if err != nil {
		return nil, err
	}
	defer fsys.Close()
	r, err := fsys.GetReader(key)
	if err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(r, serviceIconMaxBytes+1))
	r.Close()
	if err != nil {
		return nil, err
	}
	icon, err := scaleFavicon(data)
	if err != nil || icon == nil {
		return nil, err
	}
	p.favicons.mu.Lock()
	if p.favicons.runtimes == nil {
		p.favicons.runtimes = map[string]*serviceIcon{}
	}
	p.favicons.runtimes[key] = icon
	p.favicons.mu.Unlock()
	return icon, nil
}

func scaleFavicon(data []byte) (*serviceIcon, error) {
	icon := iconFromBytes(data)
	if icon == nil || icon.ext == ".svg" {
		return icon, nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if b := img.Bounds(); b.Dx() <= faviconSize && b.Dy() <= faviconSize && icon.ext == ".png" {
		return icon, nil
	}
	var out bytes.Buffer
	if err := png.Encode(&out, imaging.Fit(img, faviconSize, faviconSize, imaging.Lanczos)); err != nil {
		return nil, err
	}
	return &serviceIcon{data: out.Bytes(), ext: ".png"}, nil
}

// favicon is the storage key of svc's favicon, or "" when it has none. A stale or missing one
// is fetched first; when the service can't be reached, the stored one is kept.
func (p *Platform) favicon(ctx context.Context, svc *core.Record, now time.Time) (string, error) {
	if svc.GetString("type") != "web" || svc.GetString("release") == "" {
		return "", nil
	}
	if faviconFresh(svc, now) || p.faviconFailedRecently(svc.Id, now) {
		return faviconKey(svc), nil
	}
	// The fetch outlives a dashboard that navigates away: other requests may be waiting on it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	key, err, _ := p.favicons.group.Do(svc.Id, func() (any, error) { return p.refetchFavicon(ctx, svc.Id, now) })
	if err != nil {
		return faviconKey(svc), err
	}
	return key.(string), nil
}

func faviconFresh(svc *core.Record, now time.Time) bool {
	fetched := svc.GetDateTime("favicon_fetched_at").Time()
	return !fetched.IsZero() && now.Sub(fetched) < serviceFaviconAge
}

func faviconKey(svc *core.Record) string {
	if name := svc.GetString("favicon"); name != "" {
		return svc.BaseFilesPath() + "/" + name
	}
	return ""
}

func (p *Platform) faviconFailedRecently(id string, now time.Time) bool {
	p.favicons.mu.Lock()
	defer p.favicons.mu.Unlock()
	failed, ok := p.favicons.failed[id]
	return ok && now.Sub(failed) < serviceFaviconRetry
}

func (p *Platform) setFaviconFailed(id string, now time.Time, failed bool) {
	p.favicons.mu.Lock()
	defer p.favicons.mu.Unlock()
	if !failed {
		delete(p.favicons.failed, id)
		return
	}
	if p.favicons.failed == nil {
		p.favicons.failed = map[string]time.Time{}
	}
	p.favicons.failed[id] = now
}

func (p *Platform) refetchFavicon(ctx context.Context, id string, now time.Time) (string, error) {
	// Read again: a fetch that just finished may have stored it.
	svc, err := p.app.FindRecordById("services", id)
	if err != nil {
		return "", err
	}
	if faviconFresh(svc, now) {
		return faviconKey(svc), nil
	}
	domain := configString(p.app, "services.domain")
	ns, err := p.app.FindRecordById("namespaces", svc.GetString("namespace"))
	if domain == "" || err != nil {
		return faviconKey(svc), err
	}
	client := p.favicons.client
	if client == nil {
		client = localEdgeClient()
		defer client.CloseIdleConnections()
	}
	icon, err := fetchServiceIcon(ctx, client, serviceIconHosts(p.app, svc, serviceHost(svc.GetString("name"), ns.GetString("slug"), domain)))
	if err != nil {
		p.setFaviconFailed(svc.Id, now, true)
		if errors.Is(err, errIconUnreachable) {
			return faviconKey(svc), nil
		}
		return faviconKey(svc), err
	}
	p.setFaviconFailed(svc.Id, now, false)

	fsys, err := p.app.NewFilesystem()
	if err != nil {
		return faviconKey(svc), err
	}
	defer fsys.Close()
	stored, name := svc.GetString("favicon"), ""
	if icon != nil {
		sum := sha256.Sum256(icon.data)
		// Named by its content, so an unchanged icon isn't stored again and a changed one gets a new URL.
		name = "favicon_" + hex.EncodeToString(sum[:8]) + icon.ext
		if name != stored {
			if err := fsys.Upload(icon.data, svc.BaseFilesPath()+"/"+name); err != nil {
				return faviconKey(svc), err
			}
		}
	}
	// Straight to the database: saving the record would change its updated time and run its
	// hooks, for a field nothing else reads.
	fetched, _ := types.ParseDateTime(now)
	if _, err := p.app.DB().Update(svc.Collection().Name, dbx.Params{"favicon": name, "favicon_fetched_at": fetched.String()}, dbx.HashExp{"id": svc.Id}).Execute(); err != nil {
		return faviconKey(svc), err
	}
	if stored != "" && stored != name {
		_ = fsys.Delete(svc.BaseFilesPath() + "/" + stored)
	}
	svc.Set("favicon", name)
	return faviconKey(svc), nil
}

// serviceIconHosts is svc's platform hostname, then the custom domains the edge serves it on.
func serviceIconHosts(app core.App, svc *core.Record, platformHost string) []string {
	hosts := []string{platformHost}
	domains, err := app.FindAllRecords("domains", dbx.HashExp{"service": svc.Id})
	if err != nil {
		return hosts
	}
	lookup := newDomainLookup(app)
	for _, d := range domains {
		if lookup.active(d) {
			hosts = append(hosts, d.GetString("hostname"))
		}
	}
	return hosts
}
