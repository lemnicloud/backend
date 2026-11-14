package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/internal/migrations"
)

var (
	errNoRunner  = errors.New("no runner available")
	errNoRelease = errors.New("no ready release")
)

// How often every edge is checked even without a revision change, to undo drift.
const edgeResync = 30 * time.Second

// The supplied Caddy services set this to the installation's log directory. Keeping the
// directory on the edge host avoids baking a host filesystem layout into the backend.
const caddyLogDir = "{env.ANGEL_CADDY_LOG_DIR}"

// serviceProxyReserved are the reverse_proxy fields the backend renders itself.
// headers is not in this set: headers.response is merged, headers.request stays.
var serviceProxyReserved = map[string]bool{
	"handler":        true,
	"upstreams":      true,
	"load_balancing": true,
	"health_checks":  true,
}

var (
	edgePlatformConfigKeys = []string{"services.domain", "console.host", "storage.domain", "edge.tls_ask_url", "edge.tls_issuer", edgePageNotFoundKey, edgePageUnavailableKey}
	edgeConfigFields       = map[string][]string{
		"edges": {
			"admin_url", "admin_block", "tls_certificate", "tls_key",
			"console_upstream", "tls_dns_provider", "acme_email", "caddy_apps",
		},
		"domains":        {"service", "hostname", "verified_at", "verified_target", "verification_method", "certificate_mode", "certificate_pem", "certificate_key_encrypted", "redirect_default"},
		"services":       {"namespace", "name", "type", "port", "additional_ports", "edge_configs"},
		"edge_configs":   {"name", "config", "hidden"},
		"cells":          {"service", "desired_state", "actual_state", "ip", "ready_at"},
		"namespaces":     {"slug", "logs_account_id"},
		"volumes":        {"namespace", "name", "s3"},
		"service_routes": {"service", "namespace", "path", "target", "strip_path", "exact", "target_port"},
	}
)

func (p *Platform) bindEdges() {
	// Credentials for the DNS challenge live on the edge host, never in the database: any
	// secret-looking setting must be an environment placeholder such as {env.CLOUDFLARE_API_TOKEN}.
	p.app.OnRecordValidate("edges").BindFunc(func(e *core.RecordEvent) error {
		if _, _, err := caddyApps(e.Record.GetString("caddy_apps")); err != nil {
			return validation.Errors{"caddy_apps": validation.NewError("validation_caddy_apps", err.Error())}
		}
		raw := e.Record.GetString("tls_dns_provider")
		if raw == "" || raw == "null" {
			return e.Next()
		}
		var provider map[string]any
		if err := json.Unmarshal([]byte(raw), &provider); err != nil || provider["name"] == nil {
			return validation.Errors{"tls_dns_provider": validation.NewError("validation_dns_provider", "Use a Caddy DNS provider config with a \"name\".")}
		}
		for k, v := range provider {
			s, _ := v.(string)
			lk := strings.ToLower(k)
			secret := strings.Contains(lk, "token") || strings.Contains(lk, "secret") || strings.Contains(lk, "key") || strings.Contains(lk, "password")
			if secret && !(strings.HasPrefix(s, "{env.") && strings.HasSuffix(s, "}")) {
				return validation.Errors{"tls_dns_provider": validation.NewError("validation_secret", k+" must be an environment placeholder like {env.CLOUDFLARE_API_TOKEN}; keep the secret on the edge host.")}
			}
		}
		return e.Next()
	})

	p.app.OnRecordValidate("edge_configs").BindFunc(func(e *core.RecordEvent) error {
		raw := e.Record.GetString("config")
		if err := validateEdgeConfig(raw); err != nil {
			if proxyErr := validateServiceProxy(raw); proxyErr != nil {
				return validation.Errors{"config": err}
			}
		}
		return e.Next()
	})
	// default_enabled only attaches on create. A later change of the flag leaves each service's relation as it is.
	// Hidden only keeps the config off the tiles. The relation is what applies it.
	p.app.OnRecordCreateExecute("edge_configs").BindFunc(func(e *core.RecordEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		if !e.Record.GetBool("default_enabled") {
			return nil
		}
		return attachEdgeConfigToServices(e.App, e.Record.Id)
	})

	// Runner watches and edge reconciliation have different wake-up conditions. In
	// particular, a runner heartbeat must not cause Caddy's unchanged config to be checked.
	createdOrDeleted := func(e *core.RecordEvent) error {
		if edgeRecordAffectsConfig(e.App, e.Record) {
			p.edgeNotifier.notify()
		}
		return e.Next()
	}
	updated := func(e *core.RecordEvent) error {
		if edgeRecordAffectsConfig(e.App, e.Record) && edgeConfigChanged(e.Record) {
			p.edgeNotifier.notify()
		}
		return e.Next()
	}
	collections := []string{"platform_config", "edges", "services", "cells", "namespaces", "domains", "edge_configs", "volumes", "service_routes"}
	p.app.OnRecordAfterCreateSuccess(collections...).BindFunc(createdOrDeleted)
	p.app.OnRecordAfterDeleteSuccess(collections...).BindFunc(createdOrDeleted)
	p.app.OnRecordAfterUpdateSuccess(collections...).BindFunc(updated)
}

func edgeRecordAffectsConfig(app core.App, r *core.Record) bool {
	orig := r.Original()
	switch r.Collection().Name {
	case "platform_config":
		return edgePlatformConfigRecord(r) || edgePlatformConfigRecord(orig)
	case "edges", "namespaces", "domains", "edge_configs", "service_routes":
		return true
	case "services":
		return r.GetString("type") == "web" || (orig != nil && orig.GetString("type") == "web")
	case "volumes":
		return r.GetBool("s3") || (orig != nil && orig.GetBool("s3"))
	case "cells":
		serviceIDs := []string{r.GetString("service")}
		if orig != nil {
			serviceIDs = append(serviceIDs, orig.GetString("service"))
		}
		for _, id := range serviceIDs {
			svc, err := app.FindRecordById("services", id)
			if err != nil || svc.GetString("type") == "web" {
				return true
			}
		}
	}
	return false
}

func edgePlatformConfigRecord(r *core.Record) bool {
	return r != nil && r.GetString("scope") == "global" && slices.Contains(edgePlatformConfigKeys, r.GetString("key"))
}

func edgeConfigChanged(r *core.Record) bool {
	if r.Collection().Name == "platform_config" {
		return fieldsChanged(r, "key", "scope", "value")
	}
	return fieldsChanged(r, edgeConfigFields[r.Collection().Name]...)
}

func fieldsChanged(r *core.Record, fields ...string) bool {
	orig := r.Original()
	if orig == nil {
		return true
	}
	for _, field := range fields {
		if fmt.Sprint(orig.Get(field)) != fmt.Sprint(r.Get(field)) {
			return true
		}
	}
	return false
}

// info gives the console what it needs to show service URLs.
func (p *Platform) info(e *core.RequestEvent) error {
	return e.JSON(200, map[string]any{
		"services_domain":       configString(e.App, "services.domain"),
		"storage_domain":        configString(e.App, "storage.domain"),
		"namespace_creation":    userMayCreateNamespaces(e.App, e.Auth),
		"monitoring_url":        configString(e.App, "monitoring.public_url"),
		"file_upload_chunk_mb":  fileUploadChunkMB(e.App),
		"stay_current_required": stayCurrentRequired(e.App),
	})
}

// tlsAsk is Caddy's on-demand TLS permission check: 200 only for hostnames of web services.
func (p *Platform) tlsAsk(e *core.RequestEvent) error {
	host := strings.TrimSuffix(strings.ToLower(e.Request.URL.Query().Get("domain")), ".")
	if d, err := e.App.FindFirstRecordByData("domains", "hostname", host); err == nil {
		// Uploaded certificates replace issuance; Caddy must not fall back to ACME for them.
		if domainActive(e.App, d) && d.GetString("certificate_mode") != "uploaded" {
			return e.NoContent(200)
		}
		return e.NotFoundError("", nil)
	}
	if storageTLSHost(e.App, host) {
		return e.NoContent(200)
	}
	svc, err := webServiceByHost(e.App, host, configString(e.App, "services.domain"))
	if err != nil || svc == nil {
		return e.NotFoundError("", nil)
	}
	return e.NoContent(200)
}

func storageTLSHost(app core.App, host string) bool {
	domain := strings.ToLower(configString(app, "storage.domain"))
	if domain == "" {
		return false
	}
	rest, ok := strings.CutSuffix(strings.ToLower(host), "."+domain)
	if !ok || rest == "" || strings.Contains(rest, "..") {
		return false
	}
	parts := strings.Split(rest, ".")
	switch len(parts) {
	case 1:
		if !migrations.DNSLabelRe.MatchString(parts[0]) {
			return false
		}
		_, err := app.FindFirstRecordByData("namespaces", "slug", parts[0])
		return err == nil
	case 2:
		if !migrations.DNSLabelRe.MatchString(parts[0]) || !migrations.DNSLabelRe.MatchString(parts[1]) {
			return false
		}
		ns, err := app.FindFirstRecordByData("namespaces", "slug", parts[1])
		if err != nil {
			return false
		}
		row, err := app.FindFirstRecordByFilter("volumes", "namespace = {:n} && name = {:name} && s3 = true && desired_state != 'deleted'", map[string]any{"n": ns.Id, "name": parts[0]})
		return err == nil && migrations.DNSLabelRe.MatchString(row.GetString("name"))
	default:
		return false
	}
}

func storageDNSSlugs(app core.App, namespaces []*core.Record) []string {
	rows, err := app.FindRecordsByFilter("volumes", "s3 = true && desired_state != 'deleted'", "name", 0, 0)
	if err != nil {
		return nil
	}
	slugByID := map[string]string{}
	for _, ns := range namespaces {
		slugByID[ns.Id] = ns.GetString("slug")
	}
	seen := map[string]struct{}{}
	var slugs []string
	for _, row := range rows {
		slug, ok := slugByID[row.GetString("namespace")]
		if !ok || !migrations.DNSLabelRe.MatchString(row.GetString("name")) {
			continue
		}
		if _, ok := seen[slug]; ok || !migrations.DNSLabelRe.MatchString(slug) {
			continue
		}
		seen[slug] = struct{}{}
		slugs = append(slugs, slug)
	}
	slices.Sort(slugs)
	return slugs
}

// runEdgeReconciler checks every registered edge when its rendered config may have changed,
// and every edgeResync to repair out-of-band drift.
func (p *Platform) runEdgeReconciler(ctx context.Context) {
	ticker := time.NewTicker(edgeResync)
	defer ticker.Stop()
	for ctx.Err() == nil {
		changed := p.edgeNotifier.wait()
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
		if ctx.Err() != nil {
			return
		}
		rev, _ := CurrentRevision(p.app)
		cfg, err := renderCaddyConfig(p.app, edge)
		if err == nil {
			_, err = syncCaddyConfig(ctx, edge.GetString("admin_url"), cfg)
		}
		if err != nil {
			p.app.Logger().Warn("reconciling edge config", "edge", edge.GetString("name"), "error", err)
		}
		if serr := recordEdgeStatus(p.app, edge.Id, rev, err); serr != nil {
			p.app.Logger().Warn("recording edge status", "edge", edge.GetString("name"), "error", serr)
		}
	}
}

// recordEdgeStatus writes an edge's last contact, error and applied revision straight to the
// table. Saving the record would run the record hooks, whose change notification wakes the
// reconciler again: a push, a status save, a wake-up and another push, as fast as Caddy answers.
func recordEdgeStatus(app core.App, id string, rev int64, pushErr error) error {
	cols := dbx.Params{"last_contact": types.NowDateTime().String(), "last_error": ""}
	if pushErr != nil {
		cols["last_error"] = pushErr.Error()
	} else {
		cols["applied_revision"] = rev
	}
	_, err := app.DB().Update("edges", cols, dbx.HashExp{"id": id}).Execute()
	return err
}

// syncCaddyConfig compares Caddy's active JSON config with the rendered config and replaces
// it only when they differ. The bool reports whether /load was called.
// v0 only talks plain HTTP to an admin endpoint on the same host; remote admin
// with mutual TLS (docs/architecture.md) comes with multi-host edges.
func syncCaddyConfig(ctx context.Context, adminURL string, cfg []byte) (bool, error) {
	u, err := url.Parse(adminURL)
	if err != nil {
		return false, err
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "http" || ip == nil || !ip.IsLoopback() {
		return false, fmt.Errorf("admin URL %q: only http://127.0.0.1 style loopback admin endpoints are supported in v0", adminURL)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	base := strings.TrimRight(adminURL, "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/config/", nil)
	if err != nil {
		return false, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	const maxConfigSize = 16 << 20
	current, readErr := io.ReadAll(io.LimitReader(res.Body, maxConfigSize+1))
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body := current
		if len(body) > 2048 {
			body = body[:2048]
		}
		return false, fmt.Errorf("caddy GET /config/: %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	if readErr != nil {
		return false, fmt.Errorf("caddy GET /config/: %w", readErr)
	}
	// An active config too large to compare is replaced, so the edge can't get stuck on it.
	if len(current) <= maxConfigSize {
		equal, err := equalJSON(current, cfg)
		if err != nil {
			return false, fmt.Errorf("caddy GET /config/: %w", err)
		}
		if equal {
			return false, nil
		}
	}

	req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/load", bytes.NewReader(cfg))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return false, fmt.Errorf("caddy /load: %s: %s", res.Status, strings.TrimSpace(string(body)))
	}
	return true, nil
}

func equalJSON(a, b []byte) (bool, error) {
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false, fmt.Errorf("invalid active JSON: %w", err)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false, fmt.Errorf("invalid rendered JSON: %w", err)
	}
	return reflect.DeepEqual(av, bv), nil
}

// The HTML pages the edge serves for an unknown hostname and for a service that is down. Either
// may be empty, which keeps Caddy's plain-text responses.
const (
	edgePageNotFoundKey    = "edge.page_not_found"
	edgePageUnavailableKey = "edge.page_unavailable"
)

// edgePageResponse is a static_response that serves an HTML page. Caddy expands placeholders in
// the body, which a page written for it avoids outside its CSS.
func edgePageResponse(status any, page string) map[string]any {
	return map[string]any{
		"handler":     "static_response",
		"status_code": status,
		"headers": map[string][]string{
			"Content-Type":  {"text/html; charset=utf-8"},
			"Cache-Control": {"no-store"},
		},
		"body": page,
	}
}

// renderCaddyConfig builds an edge's full Caddy JSON config from desired state.
// The edge's own admin block is always included: /load replaces everything, and
// leaving it out would switch the admin endpoint off.
func renderCaddyConfig(app core.App, edge *core.Record) ([]byte, error) {
	domain := configString(app, "services.domain")
	if domain == "" {
		return nil, errors.New("platform_config services.domain is not set")
	}
	lookup := newDomainLookup(app)
	storageDomain := configString(app, "storage.domain")
	notFoundPage := configString(app, edgePageNotFoundKey)
	unavailablePage := configString(app, edgePageUnavailableKey)

	var routes []any
	domains, err := app.FindAllRecords("domains")
	if err != nil {
		return nil, err
	}
	customByService := map[string][]*core.Record{}
	var active []*core.Record
	var customHosts []string
	lookup.domains = domains
	for _, d := range domains {
		if lookup.active(d) {
			customByService[d.GetString("service")] = append(customByService[d.GetString("service")], d)
			active = append(active, d)
			if d.GetString("certificate_mode") != "uploaded" {
				customHosts = append(customHosts, d.GetString("hostname"))
			}
		}
	}
	slices.Sort(customHosts)
	slices.SortFunc(active, func(a, b *core.Record) int { return strings.Compare(a.GetString("hostname"), b.GetString("hostname")) })
	uploadedPairs, uploadedPolicies, uploadedHosts := uploadedCertificateTLS(app, lookup, active)
	services, err := app.FindAllRecords("services", dbx.HashExp{"type": "web"})
	if err != nil {
		return nil, err
	}
	namespaces, err := app.FindAllRecords("namespaces")
	if err != nil {
		return nil, err
	}
	type namespaceInfo struct {
		slug        string
		logsAccount int
	}
	namespaceByID := map[string]namespaceInfo{}
	for _, ns := range namespaces {
		namespaceByID[ns.Id] = namespaceInfo{slug: ns.GetString("slug"), logsAccount: ns.GetInt("logs_account_id")}
	}
	runningCells, err := app.FindAllRecords("cells", dbx.HashExp{"desired_state": "running", "actual_state": "running"})
	if err != nil {
		return nil, err
	}
	cellsByService := map[string][]*core.Record{}
	releasesByID := map[string]*core.Record{}
	for _, c := range runningCells {
		id := c.GetString("release")
		if _, ok := releasesByID[id]; !ok {
			rel, err := app.FindRecordById("releases", id)
			if err != nil {
				continue
			}
			releasesByID[id] = rel
		}
		cellsByService[c.GetString("service")] = append(cellsByService[c.GetString("service")], c)
	}
	allEdgeConfigs, err := app.FindAllRecords("edge_configs")
	if err != nil {
		return nil, err
	}
	edgeConfigByID := map[string]*core.Record{}
	for _, c := range allEdgeConfigs {
		edgeConfigByID[c.Id] = c
	}
	storageSlugs := storageDNSSlugs(app, namespaces)
	wildcardSlugs := map[string]struct{}{}
	accessLogs := map[string]any{
		// Runtime and admin logs stay in Caddy's process log; every access record goes
		// to one structured file and carries its account as a field instead.
		"default": map[string]any{"exclude": []string{"http.log.access"}},
		"access": map[string]any{
			"include": []string{"http.log.access"},
			"writer": map[string]any{
				"output":   "file",
				"filename": caddyLogDir + "/caddy-access.log",
				"roll":     false,
			},
		},
	}
	webByID := map[string]*core.Record{}
	for _, svc := range services {
		webByID[svc.Id] = svc
	}
	serviceRoutes, err := app.FindAllRecords("service_routes")
	if err != nil {
		return nil, err
	}
	// A longer path comes first, so /api/v2 isn't hidden by /api, and an exact route before
	// the other route for its path, so it isn't hidden by that route's redirect.
	slices.SortFunc(serviceRoutes, func(a, b *core.Record) int {
		if n := len(b.GetString("path")) - len(a.GetString("path")); n != 0 {
			return n
		}
		if a.GetBool("exact") != b.GetBool("exact") {
			if a.GetBool("exact") {
				return -1
			}
			return 1
		}
		return strings.Compare(a.GetString("path"), b.GetString("path"))
	})
	routesByService := map[string][]*core.Record{}
	for _, r := range serviceRoutes {
		routesByService[r.GetString("service")] = append(routesByService[r.GetString("service")], r)
	}
	// logFields names a service in its access logs.
	logFields := func(svc *core.Record, logsAccount int) []any {
		return []any{
			map[string]any{"handler": "log_append", "key": "logs_account_id", "value": fmt.Sprint(logsAccount)},
			map[string]any{"handler": "log_append", "key": "namespace_id", "value": svc.GetString("namespace")},
			map[string]any{"handler": "log_append", "key": "service_id", "value": svc.Id},
			map[string]any{"handler": "log_append", "key": "service_name", "value": svc.GetString("name")},
		}
	}
	// serviceChain is what serves a request for a service, on any hostname or path.
	serviceChain := func(svc *core.Record, logsAccount int, slot int) ([]any, error) {
		// Route to every cell its runner reports running and healthy, old or new release:
		// during a rollout both serve until the old ones are stopped.
		var upstreams []map[string]string
		for _, c := range cellsByService[svc.Id] {
			if c.GetDateTime("ready_at").IsZero() || c.GetString("ip") == "" {
				continue
			}
			port := configuredPort(releasesByID[c.GetString("release")], slot)
			if port == 0 {
				continue
			}
			upstreams = append(upstreams, map[string]string{"dial": fmt.Sprintf("%s:%d", c.GetString("ip"), port)})
		}
		extraHandlers, extras, err := mergeEdgeConfig(applicableEdgeConfigs(edgeConfigByID, svc))
		if err != nil {
			return nil, err
		}
		var handle map[string]any
		switch {
		case len(upstreams) == 0 && unavailablePage != "":
			// The servers' error routes serve the page, so it is in the config once per server
			// rather than once per stopped service.
			handle = map[string]any{"handler": "error", "status_code": 503, "error": "service not running"}
		case len(upstreams) == 0:
			handle = map[string]any{"handler": "static_response", "status_code": 503, "body": "service not running\n"}
		default:
			handle = map[string]any{
				"handler":   "reverse_proxy",
				"upstreams": upstreams,
				// Set, rather than add, the service identity so a client cannot spoof it.
				"headers": map[string]any{"request": map[string]any{"set": map[string]any{
					"X-Angel-Service-Name": []string{svc.GetString("name")},
					"X-Angel-Service-Id":   []string{svc.Id},
				}}},
				// A cell can stop a moment before Caddy drops it from the upstreams (during a
				// rollout); retrying another cell for a few seconds hides that from clients.
				"load_balancing": map[string]any{
					"selection_policy": map[string]any{"policy": "least_conn"},
					"try_duration":     "5s",
					"try_interval":     "100ms",
				},
				"health_checks": map[string]any{"passive": map[string]any{"fail_duration": "10s", "max_fails": 3}},
			}
			applyServiceProxy(handle, extras)
		}
		chain := logFields(svc, logsAccount)
		chain = append(chain, extraHandlers...)
		return append(chain, handle), nil
	}
	for _, svc := range services {
		ns, ok := namespaceByID[svc.GetString("namespace")]
		if !ok || ns.slug == "" {
			return nil, fmt.Errorf("service %s has no namespace", svc.GetString("name"))
		}
		wildcardSlugs[ns.slug] = struct{}{}
		host := serviceHost(svc.GetString("name"), ns.slug, domain)
		var hosts []string
		redirect := ""
		for _, d := range customByService[svc.Id] {
			if d.GetBool("redirect_default") {
				redirect = d.GetString("hostname")
			}
		}
		if redirect == "" {
			hosts = append(hosts, host)
		} else {
			routes = append(routes, map[string]any{
				"@id":   "redirect-" + svc.Id,
				"match": []any{map[string]any{"host": []string{host}}},
				"handle": []any{
					map[string]any{"handler": "log_append", "key": "logs_account_id", "value": fmt.Sprint(ns.logsAccount)},
					map[string]any{"handler": "log_append", "key": "namespace_id", "value": svc.GetString("namespace")},
					map[string]any{"handler": "log_append", "key": "service_id", "value": svc.Id},
					map[string]any{"handler": "log_append", "key": "service_name", "value": svc.GetString("name")},
					map[string]any{"handler": "static_response", "status_code": 308, "headers": map[string][]string{"Location": {"https://" + redirect + "{http.request.uri}"}}},
				},
				"terminal": true,
			})
		}
		for _, d := range customByService[svc.Id] {
			hosts = append(hosts, d.GetString("hostname"))
			routes = append(routes, map[string]any{
				"@id":   "domain-probe-" + d.Id,
				"match": []any{map[string]any{"host": []string{d.GetString("hostname")}, "path": []string{domainProbePath}}},
				"handle": []any{
					map[string]any{"handler": "log_append", "key": "logs_account_id", "value": fmt.Sprint(ns.logsAccount)},
					map[string]any{"handler": "log_append", "key": "namespace_id", "value": svc.GetString("namespace")},
					map[string]any{"handler": "log_append", "key": "service_id", "value": svc.Id},
					map[string]any{"handler": "log_append", "key": "service_name", "value": svc.GetString("name")},
					map[string]any{"handler": "static_response", "status_code": 200, "body": d.Id},
				},
				"terminal": true,
			})
		}
		slices.Sort(hosts)
		chain, err := serviceChain(svc, ns.logsAccount, 0)
		if err != nil {
			return nil, err
		}
		// Routes apply on all of the service's addresses, ahead of the service. Each path redirects
		// to itself with a slash, and everything under that goes to the target, path unchanged.
		for _, r := range routesByService[svc.Id] {
			target := webByID[r.GetString("target")]
			if target == nil || target.GetString("namespace") != svc.GetString("namespace") || (target.Id != svc.Id && r.GetInt("target_port") != 0) || configuredPort(target, r.GetInt("target_port")) == 0 {
				continue
			}
			path := r.GetString("path")
			targetChain, err := serviceChain(target, ns.logsAccount, r.GetInt("target_port"))
			if err != nil {
				return nil, err
			}
			if r.GetBool("exact") {
				if r.GetBool("strip_path") {
					// The path alone, stripped, is the root. The query stays.
					at := len(targetChain) - 1
					targetChain = slices.Insert(targetChain, at, any(map[string]any{"handler": "rewrite", "uri": "/"}))
				}
				routes = append(routes, map[string]any{
					"@id":      "path-route-" + r.Id,
					"match":    []any{map[string]any{"host": hosts, "path": []string{path}}},
					"handle":   targetChain,
					"terminal": true,
				})
				continue
			}
			if r.GetBool("strip_path") {
				// Just before the proxy, so the target's edge configs still see the full path.
				at := len(targetChain) - 1
				targetChain = slices.Insert(targetChain, at, any(map[string]any{"handler": "rewrite", "strip_path_prefix": path}))
			}
			routes = append(routes, map[string]any{
				"@id":   "path-route-redirect-" + r.Id,
				"match": []any{map[string]any{"host": hosts, "path": []string{path}}},
				"handle": append(logFields(target, ns.logsAccount),
					map[string]any{"handler": "static_response", "status_code": 308, "headers": map[string][]string{"Location": {"{http.request.uri.path}/{http.request.uri.prefixed_query}"}}}),
				"terminal": true,
			}, map[string]any{
				"@id":      "path-route-" + r.Id,
				"match":    []any{map[string]any{"host": hosts, "path": []string{path + "/*"}}},
				"handle":   targetChain,
				"terminal": true,
			})
		}
		routes = append(routes, map[string]any{
			"@id":      "svc-" + svc.Id,
			"match":    []any{map[string]any{"host": hosts}},
			"handle":   chain,
			"terminal": true,
		})
	}
	// The console, on its own hostname. It comes first, so no service name can shadow it.
	consoleHost := configString(app, "console.host")
	if upstream := edge.GetString("console_upstream"); consoleHost != "" && upstream != "" {
		routes = append([]any{map[string]any{
			"@id":   "console",
			"match": []any{map[string]any{"host": []string{consoleHost}}},
			"handle": []any{
				map[string]any{"handler": "log_append", "key": "logs_account_id", "value": "0"},
				map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]string{"dial": upstream}}},
			},
			"terminal": true,
		}}, routes...)
	}
	if upstream := edge.GetString("console_upstream"); upstream != "" {
		if storageDomain != "" {
			hosts := []string{"*." + storageDomain}
			for _, slug := range storageSlugs {
				hosts = append(hosts, "*."+slug+"."+storageDomain)
			}
			routes = append([]any{map[string]any{
				"@id":   "storage",
				"match": []any{map[string]any{"host": hosts}},
				"handle": []any{
					map[string]any{"handler": "log_append", "key": "logs_account_id", "value": "0"},
					map[string]any{"handler": "reverse_proxy", "upstreams": []any{map[string]string{"dial": upstream}}},
				},
				"terminal": true,
			}}, routes...)
		}
	}

	admin := map[string]any{"listen": "127.0.0.1:2019"}
	if raw := edge.GetString("admin_block"); raw != "" && raw != "null" {
		admin = map[string]any{}
		if err := json.Unmarshal([]byte(raw), &admin); err != nil {
			return nil, fmt.Errorf("edge admin_block: %w", err)
		}
	}
	notFoundResponse := map[string]any{"handler": "static_response", "status_code": 404, "body": "no such service\n"}
	if notFoundPage != "" {
		notFoundResponse = edgePageResponse(404, notFoundPage)
	}
	notFound := map[string]any{
		"handle": []any{
			map[string]any{"handler": "log_append", "key": "logs_account_id", "value": "0"},
			notFoundResponse,
		},
	}

	serverLogs := map[string]any{}
	servers := map[string]any{
		// Plain HTTP on :80 serves the same routes, for clients that don't trust the internal CA.
		"http": map[string]any{
			"listen":          []string{":80"},
			"routes":          withIDPrefix(append(slices.Clone(routes), notFound), "http-"),
			"automatic_https": map[string]any{"disable": true},
			"logs":            serverLogs,
		},
	}
	apps := map[string]any{"http": map[string]any{"servers": servers}}

	https := map[string]any{
		"listen": []string{":443"},
		"routes": withIDPrefix(append(slices.Clone(routes), notFound), "https-"),
		"logs":   serverLogs,
	}
	if unavailablePage != "" {
		// A cell that can't be reached (502), no cell to try (503) or one too slow (504) comes
		// back from reverse_proxy as an error, which these routes answer. The request keeps the
		// access-log fields its route appended. An app's own 5xx response is not an error and
		// passes through unchanged.
		errorRoutes := func(prefix string) map[string]any {
			return map[string]any{"routes": []any{map[string]any{
				"@id":      prefix + "unavailable",
				"match":    []any{map[string]any{"expression": "{http.error.status_code} in [502, 503, 504]"}},
				"handle":   []any{edgePageResponse("{http.error.status_code}", unavailablePage)},
				"terminal": true,
			}}}
		}
		servers["http"].(map[string]any)["errors"] = errorRoutes("http-")
		https["errors"] = errorRoutes("https-")
	}
	cert, key := edge.GetString("tls_certificate"), edge.GetString("tls_key")
	dnsProvider := edge.GetString("tls_dns_provider")
	if dnsProvider == "null" {
		dnsProvider = ""
	}
	// With a certificate browsers trust, the console and S3 are HTTPS only.
	if dnsProvider != "" || (cert != "" && key != "") || (configString(app, "edge.tls_ask_url") != "" && configString(app, "edge.tls_issuer") == "acme") {
		servers["http"].(map[string]any)["routes"] = withIDPrefix(append(platformRoutesToHTTPS(routes), notFound), "http-")
		https["routes"] = withIDPrefix(append(platformRoutesWithHSTS(routes), notFound), "https-")
	}
	switch askURL := configString(app, "edge.tls_ask_url"); {
	case dnsProvider != "":
		// One wildcard per namespace that has a web service, plus the console's own name
		// when that name sits outside those wildcards. A wildcard covers a single label,
		// so *.<services domain> does not cover <service>.<namespace>.<services domain>.
		var provider map[string]any
		if err := json.Unmarshal([]byte(dnsProvider), &provider); err != nil || provider["name"] == nil {
			return nil, fmt.Errorf("edge tls_dns_provider: needs a Caddy DNS provider config with a \"name\"")
		}
		names := tlsDNSNames(wildcardSlugs, domain, consoleHost)
		if storageDomain != "" {
			names = append(names, "*."+storageDomain)
			for _, slug := range storageSlugs {
				names = append(names, "*."+slug+"."+storageDomain)
			}
		}
		issuer := map[string]any{"module": "acme", "challenges": map[string]any{"dns": map[string]any{"provider": provider}}}
		if email := edge.GetString("acme_email"); email != "" {
			issuer["email"] = email
		}
		https["automatic_https"] = map[string]any{"disable": true}
		https["tls_connection_policies"] = []any{map[string]any{}}
		apps["tls"] = map[string]any{
			"certificates": map[string]any{"automate": names},
			"automation":   map[string]any{"policies": []any{map[string]any{"subjects": names, "issuers": []any{issuer}}}},
		}
		servers["https"] = https
	case cert != "" && key != "":
		// Certificate files cover angelcloud's hostnames; nothing is issued or renewed here.
		https["automatic_https"] = map[string]any{"disable": true}
		https["tls_connection_policies"] = []any{map[string]any{}}
		apps["tls"] = map[string]any{"certificates": map[string]any{"load_files": []any{map[string]any{"certificate": cert, "key": key}}}}
		servers["https"] = https
	case askURL != "":
		https["automatic_https"] = map[string]any{"disable_redirects": true}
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
		servers["https"] = https
	}

	if len(customHosts) > 0 || len(uploadedHosts) > 0 {
		tlsApp, ok := apps["tls"].(map[string]any)
		if !ok {
			tlsApp = map[string]any{}
			apps["tls"] = tlsApp
		}
		certificates, ok := tlsApp["certificates"].(map[string]any)
		if !ok {
			certificates = map[string]any{}
			tlsApp["certificates"] = certificates
		}
		if len(customHosts) > 0 {
			askURL := configString(app, "edge.tls_ask_url")
			if askURL == "" {
				return nil, errors.New("custom domains require edge.tls_ask_url")
			}
			// Custom names always use public ACME, independently of platform DNS credentials
			// or development/internal issuers. Specific policy precedes any catch-all.
			automation, ok := tlsApp["automation"].(map[string]any)
			if !ok {
				automation = map[string]any{}
				tlsApp["automation"] = automation
			}
			issuer := map[string]any{"module": "acme"}
			if email := edge.GetString("acme_email"); email != "" {
				issuer["email"] = email
			}
			policies, _ := automation["policies"].([]any)
			automation["policies"] = append([]any{map[string]any{"subjects": customHosts, "issuers": []any{issuer}, "on_demand": true}}, policies...)
			automation["on_demand"] = map[string]any{"permission": map[string]any{"module": "http", "endpoint": askURL}}
			names, _ := certificates["automate"].([]string)
			certificates["automate"] = append(names, customHosts...)
		}
		// Uploaded keys travel inline over the loopback admin API, so Caddy (a different
		// user) needs no access to backend files. Caddy's autosave keeps them, like its own ACME keys.
		if len(uploadedPairs) > 0 {
			certificates["load_pem"] = uploadedPairs
		}
		https["tls_connection_policies"] = append(uploadedPolicies, map[string]any{})
		switch auto, ok := https["automatic_https"].(map[string]any); {
		case !ok:
			https["automatic_https"] = map[string]any{"disable": true}
		case auto["disable"] != true && len(uploadedHosts) > 0:
			auto["skip_certificates"] = uploadedHosts
		}
		servers["https"] = https
	}

	extra, httpServer, err := caddyApps(edge.GetString("caddy_apps"))
	if err != nil {
		return nil, fmt.Errorf("edge caddy_apps: %w", err)
	}
	// These two fields may come from caddy_apps. Routes and listeners stay rendered.
	for _, srv := range servers {
		srv := srv.(map[string]any)
		for key, value := range httpServer {
			srv[key] = value
		}
	}
	for name, value := range extra {
		apps[name] = value
	}

	logging := map[string]any{"logs": accessLogs}
	return json.Marshal(map[string]any{"admin": admin, "apps": apps, "logging": logging})
}

// mapPlatformRoutes copies routes, passing the console's and S3's through change.
func mapPlatformRoutes(routes []any, change func(route map[string]any)) []any {
	out := make([]any, len(routes))
	for i, r := range routes {
		out[i] = r
		m := r.(map[string]any)
		if m["@id"] == "console" || m["@id"] == "storage" {
			c := maps.Clone(m)
			change(c)
			out[i] = c
		}
	}
	return out
}

func platformRoutesToHTTPS(routes []any) []any {
	return mapPlatformRoutes(routes, func(route map[string]any) {
		route["handle"] = []any{
			map[string]any{"handler": "log_append", "key": "logs_account_id", "value": "0"},
			map[string]any{"handler": "static_response", "status_code": 308, "headers": map[string][]string{"Location": {"https://{http.request.host}{http.request.uri}"}}},
		}
	})
}

func platformRoutesWithHSTS(routes []any) []any {
	return mapPlatformRoutes(routes, func(route map[string]any) {
		route["handle"] = append([]any{map[string]any{
			"handler":  "headers",
			"response": map[string]any{"set": map[string]any{"Strict-Transport-Security": []string{"max-age=31536000"}}},
		}}, route["handle"].([]any)...)
	})
}

// caddyApps reads extra Caddy apps from an edge.
// http may only set trusted_proxies and client_ip_headers on one server. The server
// name is ignored, and those fields are copied onto every rendered server.
// tls stays as rendered.
func caddyApps(raw string) (map[string]any, map[string]any, error) {
	if raw == "" || raw == "null" {
		return nil, nil, nil
	}
	apps := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &apps); err != nil || apps == nil {
		return nil, nil, errors.New("caddy_apps must be a JSON object")
	}
	var httpServer map[string]any
	for name, value := range apps {
		if name == "tls" {
			return nil, nil, errors.New("caddy_apps cannot set tls")
		}
		if name == "http" {
			server, err := httpServerOverlay(value)
			if err != nil {
				return nil, nil, err
			}
			httpServer = server
			delete(apps, name)
			continue
		}
		if value == nil {
			delete(apps, name)
			continue
		}
		if _, ok := value.(map[string]any); !ok {
			return nil, nil, fmt.Errorf("caddy app %s must be a JSON object", name)
		}
	}
	return apps, httpServer, nil
}

// httpServerOverlay keeps the two server fields an operator can set under http.
// Anything else would replace routes, listeners, or the rendered app.
func httpServerOverlay(value any) (map[string]any, error) {
	httpApp, ok := value.(map[string]any)
	if !ok || len(httpApp) == 0 {
		return nil, errors.New("caddy_apps http cannot replace the rendered app")
	}
	for key := range httpApp {
		if key != "servers" {
			return nil, fmt.Errorf("caddy_apps http cannot set %s", key)
		}
	}
	servers, ok := httpApp["servers"].(map[string]any)
	if !ok || len(servers) != 1 {
		return nil, errors.New("caddy_apps http.servers must contain one server")
	}
	var raw any
	for _, raw = range servers {
	}
	srv, ok := raw.(map[string]any)
	if !ok || len(srv) == 0 {
		return nil, errors.New("caddy_apps http server must set trusted_proxies or client_ip_headers")
	}
	out := map[string]any{}
	for key, val := range srv {
		switch key {
		case "trusted_proxies":
			src, ok := val.(map[string]any)
			name, _ := src["source"].(string)
			if !ok || name == "" {
				return nil, errors.New("caddy_apps http trusted_proxies needs a source")
			}
			out[key] = src
		case "client_ip_headers":
			list, ok := val.([]any)
			if !ok || len(list) == 0 {
				return nil, errors.New("caddy_apps http client_ip_headers must be a list of header names")
			}
			headers := make([]string, len(list))
			for i, header := range list {
				name, ok := header.(string)
				if !ok || name == "" {
					return nil, errors.New("caddy_apps http client_ip_headers must be a list of header names")
				}
				headers[i] = name
			}
			out[key] = headers
		default:
			return nil, fmt.Errorf("caddy_apps http server cannot set %s", key)
		}
	}
	return out, nil
}

// tlsDNSNames is the ACME subject list for DNS-01: *.<slug>.<domain> for each namespace
// that has a web service, then the console hostname when no namespace wildcard covers it.
func tlsDNSNames(slugs map[string]struct{}, domain, consoleHost string) []string {
	names := make([]string, 0, len(slugs)+1)
	parents := make([]string, 0, len(slugs))
	for slug := range slugs {
		parent := slug + "." + domain
		parents = append(parents, parent)
		names = append(names, "*."+parent)
	}
	slices.Sort(names)
	if consoleHost == "" {
		return names
	}
	for _, parent := range parents {
		if coveredBy(consoleHost, parent) {
			return names
		}
	}
	return append(names, consoleHost)
}

// coveredBy reports whether host is one label under domain, so the domain's wildcard covers it.
func coveredBy(host, domain string) bool {
	name, ok := strings.CutSuffix(host, "."+domain)
	return ok && name != "" && !strings.Contains(name, ".")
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

// ServicesDomain is the global platform_config value services.domain, or "" when it is unset.
func ServicesDomain(app core.App) string {
	return configString(app, "services.domain")
}

// applyServiceProxy adds operator fields onto a rendered reverse_proxy.
// Fields the backend already set are left as rendered. headers.response is the
// exception: it is copied on, and headers.request stays the service identity.
func applyServiceProxy(handle, extra map[string]any) {
	for key, value := range extra {
		if key == "headers" {
			mergeProxyResponseHeaders(handle, value)
			continue
		}
		if serviceProxyReserved[key] {
			continue
		}
		if _, exists := handle[key]; exists {
			continue
		}
		handle[key] = value
	}
}

func mergeProxyResponseHeaders(handle map[string]any, value any) {
	extra, ok := value.(map[string]any)
	if !ok {
		return
	}
	response, ok := extra["response"].(map[string]any)
	if !ok {
		return
	}
	headers, _ := handle["headers"].(map[string]any)
	if headers == nil {
		headers = map[string]any{}
		handle["headers"] = headers
	}
	headers["response"] = response
}

// applicableEdgeConfigs is the configs this service's relation includes.
// Hidden does not apply a config on its own.
func applicableEdgeConfigs(all map[string]*core.Record, svc *core.Record) []*core.Record {
	records := []*core.Record{}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(svc.GetStringSlice("edge_configs")))) {
		if rec, ok := all[id]; ok {
			records = append(records, rec)
		}
	}
	slices.SortFunc(records, func(a, b *core.Record) int {
		return strings.Compare(a.GetString("name"), b.GetString("name"))
	})
	return records
}

// mergeEdgeConfig inserts handler JSON into the route and merges every other object onto the proxy.
func mergeEdgeConfig(records []*core.Record) ([]any, map[string]any, error) {
	var handlers []any
	extras := map[string]any{}
	for _, rec := range records {
		raw := rec.GetString("config")
		if parsed, err := parseEdgeHandlers(raw); err == nil {
			handlers = append(handlers, parsed...)
			continue
		}
		extra, err := proxyObject(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("edge config %s: %w", rec.GetString("name"), err)
		}
		for key, value := range extra {
			extras[key] = value
		}
	}
	return handlers, extras, nil
}

// attachDefaultEdgeConfigs adds every default_enabled config to a service being created.
func attachDefaultEdgeConfigs(app core.App, rec *core.Record) error {
	defaults, err := app.FindAllRecords("edge_configs", dbx.HashExp{"default_enabled": true})
	if err != nil {
		return err
	}
	ids := rec.GetStringSlice("edge_configs")
	for _, cfg := range defaults {
		if slices.Contains(ids, cfg.Id) {
			continue
		}
		ids = append(ids, cfg.Id)
	}
	if len(ids) > 0 {
		rec.Set("edge_configs", ids)
	}
	return nil
}

// attachEdgeConfigToServices links a newly created default config onto services that already exist.
func attachEdgeConfigToServices(app core.App, id string) error {
	services, err := app.FindAllRecords("services")
	if err != nil {
		return err
	}
	for _, svc := range services {
		ids := svc.GetStringSlice("edge_configs")
		if slices.Contains(ids, id) {
			continue
		}
		svc.Set("edge_configs", append(ids, id))
		if err := app.Save(svc); err != nil {
			return err
		}
	}
	return nil
}

func proxyObject(raw string) (map[string]any, error) {
	if raw == "" || raw == "null" {
		return nil, errors.New("config must be a JSON object")
	}
	extra := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &extra); err != nil || extra == nil {
		return nil, errors.New("config must be a JSON object")
	}
	return extra, nil
}

func validateEdgeConfig(raw string) error {
	if _, err := parseEdgeHandlers(raw); err != nil {
		return validation.NewError("validation_edge_config", err.Error())
	}
	return nil
}

// parseEdgeHandlers accepts one Caddy handler object, or a list of them.
// Each object needs a string handler name.
func parseEdgeHandlers(raw string) ([]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, errors.New("add a Caddy handler")
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, errors.New("config must be a JSON object or a list of them")
	}
	switch v := value.(type) {
	case map[string]any:
		if err := requireEdgeHandler(v); err != nil {
			return nil, err
		}
		return []any{v}, nil
	case []any:
		if len(v) == 0 {
			return nil, errors.New("add a Caddy handler")
		}
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("each entry must be a Caddy handler object")
			}
			if err := requireEdgeHandler(obj); err != nil {
				return nil, err
			}
		}
		return v, nil
	default:
		return nil, errors.New("config must be a JSON object or a list of them")
	}
}

func requireEdgeHandler(obj map[string]any) error {
	name, ok := obj["handler"].(string)
	if !ok || name == "" {
		return errors.New("each handler needs a string handler name")
	}
	return nil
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
