package platform

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// A probe sends one GET to a web service's platform hostname, through the edge on this host,
// and reports what came back. It lets agents and scripts check that a deployed service answers,
// without a browser. It can only reach the service it names, never an arbitrary URL: the host is
// built from the service, the caller supplies only the path, and redirects aren't followed.

const (
	probeBodyLimit = 2048
	probeTimeout   = 10 * time.Second
)

// probeHeaders are the response headers a probe reports.
var probeHeaders = []string{"Content-Type", "Content-Length", "Location", "Cache-Control", "Server"}

type probeResult struct {
	URL        string            `json:"url"`
	Status     int               `json:"status,omitempty"`
	DurationMS int64             `json:"duration_ms"`
	Headers    map[string]string `json:"headers,omitempty"`
	Body       string            `json:"body,omitempty"`
	Truncated  bool              `json:"truncated,omitempty"`
	Binary     bool              `json:"binary,omitempty"`
	Error      string            `json:"error,omitempty"`
}

// probeClient sends every request to the edge at edge (host:port) and never follows redirects.
func probeClient(edge string) *http.Client {
	return &http.Client{
		Timeout: probeTimeout,
		Transport: &http.Transport{
			// Loopback only: see localEdgeClient.
			TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}, //nolint:gosec
			DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
				return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", edge)
			},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// probePath checks the path and query a probe may request.
func probePath(raw string) (string, bool) {
	if raw == "" {
		return "/", true
	}
	if len(raw) > 2048 || !strings.HasPrefix(raw, "/") || strings.HasPrefix(raw, "//") ||
		strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsControl(r) || r == ' ' || r == '#' || r == '\\' }) {
		return "", false
	}
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Host != "" || u.Scheme != "" {
		return "", false
	}
	return raw, true
}

func (p *Platform) probeService(e *core.RequestEvent) error {
	svc, err := domainService(e, "readers")
	if err != nil {
		return err
	}
	path, ok := probePath(e.Request.URL.Query().Get("path"))
	if !ok {
		return e.BadRequestError("Use a path that starts with /, such as /health, up to 2048 characters.", nil)
	}
	if svc.GetString("type") != "web" {
		return e.BadRequestError("Only web services have a public URL to probe.", nil)
	}
	host := serviceHostOf(e.App, svc)
	if host == "" {
		return e.Error(http.StatusServiceUnavailable, "Service URLs aren't configured in this service's region.", nil)
	}
	if wait := p.probeLimits.take(svc.Id); wait > 0 {
		e.Response.Header().Set("Retry-After", strconv.Itoa(int(wait.Round(time.Second)/time.Second)+1))
		return e.TooManyRequestsError("Too many probes of this service. Try again shortly.", nil)
	}
	target := "https://" + host + path
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, p.probe(e.Request.Context(), target, edgeDialAddress(e.App, serviceRegionID(e.App, svc))))
}

// probe sends the request and describes the outcome. A failure to connect is a result, not an
// error: it is what the caller wants to know.
// edge is the region edge's address to connect to; without one, the edge on this host.
func (p *Platform) probe(ctx context.Context, target string, edge ...string) probeResult {
	result := probeResult{URL: target}
	base := p.probeClient
	if base == nil {
		addr := "127.0.0.1:443"
		if len(edge) > 0 && edge[0] != "" {
			addr = edge[0]
		}
		base = probeClient(addr)
		defer base.CloseIdleConnections()
	}
	// Whatever client is used, a redirect is reported, never followed off the service.
	client := *base
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		result.Error = "Could not build the request."
		return result
	}
	req.Header.Set("User-Agent", "Angelbase-Probe/1")
	started := time.Now()
	res, err := client.Do(req)
	if err != nil {
		result.DurationMS = time.Since(started).Milliseconds()
		var timeout interface{ Timeout() bool }
		if errors.As(err, &timeout) && timeout.Timeout() {
			result.Error = "The service didn't answer within 10 seconds."
		} else {
			result.Error = "The service couldn't be reached."
		}
		return result
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, probeBodyLimit+1))
	result.DurationMS = time.Since(started).Milliseconds()
	result.Status = res.StatusCode
	for _, name := range probeHeaders {
		if value := res.Header.Get(name); value != "" {
			if result.Headers == nil {
				result.Headers = map[string]string{}
			}
			result.Headers[strings.ToLower(name)] = value
		}
	}
	if err != nil {
		result.Error = "The response body couldn't be read in full."
	}
	if len(raw) > probeBodyLimit {
		raw, result.Truncated = raw[:probeBodyLimit], true
	}
	// Cutting the body may split a character; drop the partial one before checking for text.
	for i := 0; result.Truncated && i < utf8.UTFMax-1 && len(raw) > 0 && !utf8.Valid(raw); i++ {
		raw = raw[:len(raw)-1]
	}
	if utf8.Valid(raw) {
		result.Body = string(raw)
	} else {
		result.Binary = true
	}
	return result
}
