package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

var (
	errNoRunner  = errors.New("no runner available")
	errNoRelease = errors.New("no ready release")
)

// How often every edge is re-pushed even without a revision change, to undo drift.
const edgeResync = 30 * time.Second

// info gives the console what it needs to show service URLs.
func (p *Platform) info(e *core.RequestEvent) error {
	return e.JSON(200, map[string]string{"services_domain": configString(e.App, "services.domain")})
}

// tlsAsk is Caddy's on-demand TLS permission check: 200 only for hostnames of web services.
func (p *Platform) tlsAsk(e *core.RequestEvent) error {
	host := strings.ToLower(e.Request.URL.Query().Get("domain"))
	domain := configString(e.App, "services.domain")
	name, ok := strings.CutSuffix(host, "."+domain)
	if domain == "" || !ok || strings.Contains(name, ".") {
		return e.NotFoundError("", nil)
	}
	svc, err := e.App.FindFirstRecordByData("services", "name", name)
	if err != nil || svc.GetString("type") != "web" {
		return e.NotFoundError("", nil)
	}
	return e.NoContent(200)
}

// runEdgeReconciler pushes the rendered Caddy config to every registered edge whenever
// the revision changes, and every edgeResync regardless.
func (p *Platform) runEdgeReconciler(ctx context.Context) {
	ticker := time.NewTicker(edgeResync)
	defer ticker.Stop()
	for {
		changed := p.notifier.wait()
		p.reconcileEdges(ctx)
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-ticker.C:
		}
	}
}

func (p *Platform) reconcileEdges(ctx context.Context) {
	edges, err := p.app.FindAllRecords("edges")
	if err != nil {
		return
	}
	for _, edge := range edges {
		rev, _ := CurrentRevision(p.app)
		cfg, err := renderCaddyConfig(p.app, edge)
		if err == nil {
			err = loadCaddyConfig(ctx, edge.GetString("admin_url"), cfg)
		}
		edge, ferr := p.app.FindRecordById("edges", edge.Id)
		if ferr != nil {
			continue
		}
		edge.Set("last_contact", types.NowDateTime())
		if err != nil {
			edge.Set("last_error", err.Error())
			p.app.Logger().Warn("pushing edge config", "edge", edge.GetString("name"), "error", err)
		} else {
			edge.Set("last_error", "")
			edge.Set("applied_revision", rev)
		}
		_ = p.app.Save(edge)
	}
}

// loadCaddyConfig replaces Caddy's whole config through its admin API.
// v0 only talks plain HTTP to an admin endpoint on the same host; remote admin
// with mutual TLS (docs/architecture.md) comes with multi-host edges.
func loadCaddyConfig(ctx context.Context, adminURL string, cfg []byte) error {
	u, err := url.Parse(adminURL)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("admin URL %q: only http://127.0.0.1 style loopback admin endpoints are supported in v0", adminURL)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(adminURL, "/")+"/load", bytes.NewReader(cfg))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("caddy /load: %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	return nil
}

// renderCaddyConfig builds an edge's full Caddy JSON config from desired state.
// The edge's own admin block is always included: /load replaces everything, and
// leaving it out would switch the admin endpoint off.
func renderCaddyConfig(app core.App, edge *core.Record) ([]byte, error) {
	domain := configString(app, "services.domain")
	if domain == "" {
		return nil, errors.New("platform_config services.domain is not set")
	}

	var routes []any
	services, err := app.FindAllRecords("services", dbx.HashExp{"type": "web"})
	if err != nil {
		return nil, err
	}
	for _, svc := range services {
		// Route to every cell its runner reports running and healthy, old or new release:
		// during a rollout both serve until the old ones are stopped.
		cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running", "actual_state": "running"})
		if err != nil {
			return nil, err
		}
		var upstreams []map[string]string
		for _, c := range cells {
			if c.GetDateTime("ready_at").IsZero() || c.GetString("ip") == "" {
				continue
			}
			upstreams = append(upstreams, map[string]string{"dial": fmt.Sprintf("%s:%d", c.GetString("ip"), svc.GetInt("port"))})
		}
		host := svc.GetString("name") + "." + domain
		var handle map[string]any
		if len(upstreams) == 0 {
			handle = map[string]any{"handler": "static_response", "status_code": 503, "body": "service not running\n"}
		} else {
			handle = map[string]any{
				"handler":   "reverse_proxy",
				"upstreams": upstreams,
				// A cell can stop a moment before Caddy drops it from the upstreams (during a
				// rollout); retrying another cell for a few seconds hides that from clients.
				"load_balancing": map[string]any{
					"selection_policy": map[string]any{"policy": "least_conn"},
					"try_duration":     "5s",
					"try_interval":     "100ms",
				},
				"health_checks": map[string]any{"passive": map[string]any{"fail_duration": "10s", "max_fails": 3}},
			}
		}
		routes = append(routes, map[string]any{
			"@id":      "svc-" + svc.GetString("name"),
			"match":    []any{map[string]any{"host": []string{host}}},
			"handle":   []any{handle},
			"terminal": true,
		})
	}
	routes = append(routes, map[string]any{
		"handle": []any{map[string]any{"handler": "static_response", "status_code": 404, "body": "no such service\n"}},
	})

	admin := map[string]any{"listen": "127.0.0.1:2019"}
	if raw := edge.GetString("admin_block"); raw != "" && raw != "null" {
		admin = map[string]any{}
		if err := json.Unmarshal([]byte(raw), &admin); err != nil {
			return nil, fmt.Errorf("edge admin_block: %w", err)
		}
	}

	servers := map[string]any{
		// Plain HTTP on :80 serves the same routes, for clients that don't trust the internal CA.
		"http": map[string]any{
			"listen":          []string{":80"},
			"routes":          withIDPrefix(routes, "http-"),
			"automatic_https": map[string]any{"disable": true},
		},
	}
	apps := map[string]any{"http": map[string]any{"servers": servers}}

	if askURL := configString(app, "edge.tls_ask_url"); askURL != "" {
		servers["https"] = map[string]any{
			"listen":          []string{":443"},
			"routes":          withIDPrefix(routes, "https-"),
			"automatic_https": map[string]any{"disable_redirects": true},
		}
		issuer := map[string]any{"module": "internal"}
		if configString(app, "edge.tls_issuer") == "acme" {
			issuer = map[string]any{"module": "acme"}
		}
		apps["tls"] = map[string]any{
			"automation": map[string]any{
				"policies":  []any{map[string]any{"issuers": []any{issuer}, "on_demand": true}},
				"on_demand": map[string]any{"permission": map[string]any{"module": "http", "endpoint": askURL}},
			},
		}
	}

	return json.Marshal(map[string]any{"admin": admin, "apps": apps})
}

// withIDPrefix copies routes with their @id prefixed: Caddy requires every @id to be unique
// across the whole config, and the same routes are served on both :80 and :443.
func withIDPrefix(routes []any, prefix string) []any {
	out := make([]any, len(routes))
	for i, r := range routes {
		m := map[string]any{}
		for k, v := range r.(map[string]any) {
			m[k] = v
		}
		if id, ok := m["@id"].(string); ok {
			m["@id"] = prefix + id
		}
		out[i] = m
	}
	return out
}

// configString reads a global platform_config value that is a JSON string.
func configString(app core.App, key string) string {
	rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", dbx.Params{"k": key})
	if err != nil {
		return ""
	}
	var s string
	_ = json.Unmarshal([]byte(rec.GetString("value")), &s)
	return s
}
