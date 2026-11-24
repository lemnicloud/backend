package platform

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/golang-jwt/jwt/v5"

	// So a time zone can be checked on a host with no zone files.
	_ "time/tzdata"
)

// Caddy verifies the dashboard JWT and passes the resulting namespace username to Grafana.
const (
	monitoringURLHeader       = "X-Angelcloud-Grafana-Url"
	monitoringReferrerHeader  = "X-Angelcloud-Grafana-Referrer"
	monitoringJWTSecretKey    = "monitoring.jwt_secret"
	monitoringJWTLifetime     = time.Hour
	grafanaMainOrg            = 1
	grafanaDatasourceName     = "VictoriaMetrics"
	grafanaLogsDatasourceName = "VictoriaLogs"
	grafanaLogsDatasourceType = "victoriametrics-logs-datasource"
)

type grafanaConfig struct {
	url, user, password, datasourceURL, dashboardUID string
}

// loadGrafanaConfig reads the monitoring.* platform_config keys. ok is false when any is unset.
func loadGrafanaConfig(app core.App) (c grafanaConfig, ok bool) {
	c = grafanaConfig{
		url:           strings.TrimRight(configString(app, "monitoring.grafana_url"), "/"),
		user:          configString(app, "monitoring.grafana_user"),
		password:      configString(app, "monitoring.grafana_password"),
		datasourceURL: configString(app, "monitoring.datasource_url"),
		dashboardUID:  configString(app, "monitoring.dashboard_uid"),
	}
	return c, c.url != "" && c.user != "" && c.password != "" && c.datasourceURL != "" && c.dashboardUID != ""
}

// grafanaLogin is the Grafana user, and the org name, of a namespace.
func grafanaLogin(namespaceID string) string {
	return "angelcloud-ns-" + namespaceID
}

type grafanaError struct {
	status int
	body   string
}

func (e *grafanaError) Error() string {
	return fmt.Sprintf("grafana: %d %s", e.status, e.body)
}

func isGrafanaStatus(err error, status int) bool {
	var ge *grafanaError
	return errors.As(err, &ge) && ge.status == status
}

var grafanaHTTP = &http.Client{Timeout: 15 * time.Second}

// do calls Grafana's HTTP API as the admin, in org when org > 0. body and out may be nil.
func (c grafanaConfig) do(ctx context.Context, method, path string, org int, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, r)
	if err != nil {
		return err
	}
	req.SetBasicAuth(c.user, c.password)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if org > 0 {
		req.Header.Set("X-Grafana-Org-Id", strconv.Itoa(org))
	}
	resp, err := grafanaHTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 300 {
		return &grafanaError{resp.StatusCode, strings.TrimSpace(string(raw))}
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

func (p *Platform) bindMonitoring() {
	p.app.OnRecordValidate("users").BindFunc(func(e *core.RecordEvent) error {
		if !validTimezone(e.Record.GetString("timezone")) {
			return validation.Errors{"timezone": validation.NewError("validation_timezone", "Choose a time zone from the list.")}
		}
		return e.Next()
	})
	p.app.OnRecordAfterDeleteSuccess("namespaces").BindFunc(func(e *core.RecordEvent) error {
		p.monitoringMu.Lock()
		delete(p.monitoringSetup, e.Record.Id)
		p.monitoringMu.Unlock()
		if org := e.Record.GetInt("grafana_org_id"); org > 0 {
			go deleteGrafanaTenant(e.App, org, e.Record.Id)
		}
		return e.Next()
	})
}

type monitoringClaims struct {
	Namespace string `json:"namespace"`
	jwt.RegisteredClaims
}

// monitoringPublicURL is the HTTPS base URL used by browsers and by referrer validation.
func monitoringPublicURL(app core.App) *url.URL {
	u, err := url.Parse(configString(app, "monitoring.public_url"))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil
	}
	u.Host = strings.ToLower(strings.TrimSuffix(u.Host, ":443"))
	return u
}

// monitoringDashboardURL provisions the namespace and returns the iframe's direct URL.
func (p *Platform) monitoringDashboardURL(e *core.RequestEvent) error {
	cfg, ok := loadGrafanaConfig(e.App)
	publicURL := monitoringPublicURL(e.App)
	secret := configString(e.App, monitoringJWTSecretKey)
	if !ok || publicURL == nil || len(secret) < 32 {
		return e.NotFoundError("Monitoring isn't set up.", nil)
	}
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.ForbiddenError("You can't view this service.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !hasNamespaceAccess(e.App, ns, e.Auth.Id, "readers") {
		return e.ForbiddenError("You can't view this service.", nil)
	}

	if err := p.setupGrafanaOnce(e, cfg, ns); err != nil {
		e.App.Logger().Error("monitoring: grafana setup failed", "namespace", ns.Id, "error", err)
		return e.InternalServerError("Monitoring is unavailable. Try again later.", nil)
	}
	// Another visit may have just created the org.
	if ns, err = e.App.FindRecordById("namespaces", ns.Id); err != nil || !hasNamespaceAccess(e.App, ns, e.Auth.Id, "readers") {
		return e.ForbiddenError("You can't view this service.", nil)
	}

	claims := monitoringClaims{
		Namespace: ns.Id,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(time.Now().Add(monitoringJWTLifetime)),
		},
	}
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		return e.InternalServerError("Monitoring is unavailable. Try again later.", err)
	}

	dashboardURL := publicURL.JoinPath("d", url.PathEscape(cfg.dashboardUID), "angelcloud-service")
	query := url.Values{
		"orgId":          {strconv.Itoa(ns.GetInt("grafana_org_id"))},
		"timezone":       {grafanaTimezone(e.Auth.GetString("timezone"))},
		"var-service_id": {svc.Id},
		"refresh":        {"1m"},
		"token":          {token},
	}
	if theme := e.Request.URL.Query().Get("theme"); theme == "light" || theme == "dark" {
		query.Set("theme", theme)
	}
	dashboardURL.RawQuery = query.Encode() + "&kiosk&_dash.hideLinks"
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]string{"url": dashboardURL.String()})
}

// validTimezone reports whether value can be a user's time zone: empty for the default, or an
// IANA name. time.LoadLocation also takes "Local", which means nothing to a user.
func validTimezone(value string) bool {
	if value == "" {
		return true
	}
	if value == "Local" {
		return false
	}
	_, err := time.LoadLocation(value)
	return err == nil
}

// grafanaTimezone is a user's time zone as Grafana's URL takes it, where UTC is written utc.
func grafanaTimezone(value string) string {
	if value == "" || value == "UTC" {
		return "utc"
	}
	return value
}

// grafanaSetupFor is how long a namespace's Grafana setup is trusted before checking it again.
const grafanaSetupFor = 5 * time.Minute

type grafanaSetup struct {
	mu   sync.Mutex
	done time.Time
}

// setupGrafanaOnce runs provisionGrafana for a namespace unless that just succeeded. Two first
// visits to one namespace wait for each other. Other namespaces aren't held up.
func (p *Platform) setupGrafanaOnce(e *core.RequestEvent, cfg grafanaConfig, ns *core.Record) error {
	p.monitoringMu.Lock()
	if p.monitoringSetup == nil {
		p.monitoringSetup = map[string]*grafanaSetup{}
	}
	setup := p.monitoringSetup[ns.Id]
	if setup == nil {
		setup = &grafanaSetup{}
		p.monitoringSetup[ns.Id] = setup
	}
	p.monitoringMu.Unlock()

	setup.mu.Lock()
	defer setup.mu.Unlock()
	if time.Since(setup.done) < grafanaSetupFor {
		return nil
	}
	if err := provisionGrafana(e.Request.Context(), e.App, cfg, ns); err != nil {
		return err
	}
	setup.done = time.Now()
	return nil
}

// verifyMonitoring is Caddy's forward_auth check. Grafana API requests can inherit
// the dashboard JWT from the browser's same-origin Referer.
func (p *Platform) verifyMonitoring(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	publicURL := monitoringPublicURL(e.App)
	secret := configString(e.App, monitoringJWTSecretKey)
	if publicURL == nil || len(secret) < 32 {
		return e.UnauthorizedError("", nil)
	}
	requestURL, err := url.ParseRequestURI(e.Request.Header.Get(monitoringURLHeader))
	if err != nil || requestURL.User != nil || (requestURL.IsAbs() && (requestURL.Scheme != publicURL.Scheme || requestURL.Host != publicURL.Host)) {
		return e.UnauthorizedError("", nil)
	}
	query, err := url.ParseQuery(requestURL.RawQuery)
	if err != nil {
		return e.UnauthorizedError("", nil)
	}
	if !query.Has("token") {
		referrer, err := url.Parse(e.Request.Header.Get(monitoringReferrerHeader))
		if err != nil || referrer.Scheme != publicURL.Scheme || referrer.Host != publicURL.Host || referrer.User != nil {
			return e.UnauthorizedError("", nil)
		}
		query, err = url.ParseQuery(referrer.RawQuery)
		if err != nil {
			return e.UnauthorizedError("", nil)
		}
	}
	if len(query["token"]) != 1 {
		return e.UnauthorizedError("", nil)
	}
	var claims monitoringClaims
	_, err = jwt.ParseWithClaims(query.Get("token"), &claims, func(*jwt.Token) (any, error) {
		return []byte(secret), nil
	}, jwt.WithValidMethods([]string{jwt.SigningMethodHS256.Alg()}), jwt.WithExpirationRequired())
	if err != nil || claims.Namespace == "" {
		return e.UnauthorizedError("", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", claims.Namespace)
	if err != nil || ns.GetInt("grafana_org_id") <= 0 {
		return e.UnauthorizedError("", nil)
	}
	e.Response.Header().Set("Remote-User", grafanaLogin(ns.Id))
	return e.NoContent(http.StatusOK)
}

// provisionGrafana gets or creates the namespace's org, datasource, dashboard copy and
// Viewer user. Each step is idempotent, so a failed run is finished by the next one.
func provisionGrafana(ctx context.Context, app core.App, cfg grafanaConfig, ns *core.Record) error {
	org, err := ensureGrafanaOrg(ctx, cfg, ns.Id, ns.GetInt("grafana_org_id"))
	if err != nil {
		return fmt.Errorf("org: %w", err)
	}
	if org != ns.GetInt("grafana_org_id") {
		// ns was read before Grafana's slow calls: save only this field on a fresh copy, so an
		// old balance or membership list isn't written back.
		err := app.RunInTransaction(func(tx core.App) error {
			fresh, err := tx.FindRecordById("namespaces", ns.Id)
			if err != nil {
				return err
			}
			fresh.Set("grafana_org_id", org)
			return tx.Save(fresh)
		})
		if err != nil {
			return err
		}
		ns.Set("grafana_org_id", org)
	}
	if err := ensureGrafanaDatasource(ctx, cfg, org, ns.Id); err != nil {
		return fmt.Errorf("datasource: %w", err)
	}
	if err := ensureGrafanaLogsDatasource(ctx, app, cfg, org, ns); err != nil {
		return fmt.Errorf("logs datasource: %w", err)
	}
	if err := syncGrafanaDashboard(ctx, cfg, org); err != nil {
		return fmt.Errorf("dashboard: %w", err)
	}
	if err := ensureGrafanaUser(ctx, cfg, org, grafanaLogin(ns.Id)); err != nil {
		return fmt.Errorf("user: %w", err)
	}
	return nil
}

// ensureGrafanaOrg returns the namespace's org id. A stored id counts only if that org
// still exists under the namespace's name.
func ensureGrafanaOrg(ctx context.Context, cfg grafanaConfig, namespaceID string, id int) (int, error) {
	name := grafanaLogin(namespaceID)
	if id > 0 {
		var org struct {
			Name string `json:"name"`
		}
		err := cfg.do(ctx, http.MethodGet, "/api/orgs/"+strconv.Itoa(id), 0, nil, &org)
		if err == nil && org.Name == name {
			return id, nil
		}
		if err != nil && !isGrafanaStatus(err, http.StatusNotFound) {
			return 0, err
		}
	}
	var created struct {
		OrgID int `json:"orgId"`
	}
	err := cfg.do(ctx, http.MethodPost, "/api/orgs", 0, map[string]string{"name": name}, &created)
	if isGrafanaStatus(err, http.StatusConflict) {
		var found struct {
			ID int `json:"id"`
		}
		err = cfg.do(ctx, http.MethodGet, "/api/orgs/name/"+url.PathEscape(name), 0, nil, &found)
		return found.ID, err
	}
	return created.OrgID, err
}

// ensureGrafanaDatasource makes the org's VictoriaMetrics datasource, found by name, match
// the config. Every query through it carries extra_label=namespace_id=<namespace>.
func ensureGrafanaDatasource(ctx context.Context, cfg grafanaConfig, org int, namespaceID string) error {
	return ensureGrafanaDatasourceByName(ctx, cfg, org, grafanaDatasourceName, map[string]any{
		"name":      grafanaDatasourceName,
		"type":      "prometheus",
		"access":    "proxy",
		"url":       cfg.datasourceURL,
		"isDefault": true,
		"jsonData":  map[string]any{"customQueryParameters": "extra_label=namespace_id=" + namespaceID},
	})
}

// ensureGrafanaLogsDatasource makes the org's VictoriaLogs datasource, found by name.
// Its queries carry this namespace's tenant, so the org cannot read another namespace's logs.
// Tenant 0 holds logs from before tenants, and is never attached. No logs URL means no datasource.
func ensureGrafanaLogsDatasource(ctx context.Context, app core.App, cfg grafanaConfig, org int, ns *core.Record) error {
	logsURL := strings.TrimRight(configString(app, logsVictoriaURLKey), "/")
	account := ns.GetInt("logs_account_id")
	if logsURL == "" || account < 1 {
		return nil
	}
	return ensureGrafanaDatasourceByName(ctx, cfg, org, grafanaLogsDatasourceName, map[string]any{
		"name":      grafanaLogsDatasourceName,
		"type":      grafanaLogsDatasourceType,
		"access":    "proxy",
		"url":       logsURL,
		"isDefault": false,
		"jsonData": map[string]any{
			"multitenancyHeaders": map[string]string{
				"AccountID": strconv.Itoa(account),
				"ProjectID": "0",
			},
		},
	})
}

// ensureGrafanaDatasourceByName updates the org's datasource of this name, or creates it.
func ensureGrafanaDatasourceByName(ctx context.Context, cfg grafanaConfig, org int, name string, body map[string]any) error {
	var found struct {
		UID string `json:"uid"`
	}
	err := cfg.do(ctx, http.MethodGet, "/api/datasources/name/"+url.PathEscape(name), org, nil, &found)
	if isGrafanaStatus(err, http.StatusNotFound) {
		return cfg.do(ctx, http.MethodPost, "/api/datasources", org, body, nil)
	}
	if err != nil {
		return err
	}
	body["uid"] = found.UID
	return cfg.do(ctx, http.MethodPut, "/api/datasources/uid/"+url.PathEscape(found.UID), org, body, nil)
}

// syncGrafanaDashboard copies the main org's dashboard into org, under the same uid,
// when the copy is missing or differs from the source.
func syncGrafanaDashboard(ctx context.Context, cfg grafanaConfig, org int) error {
	path := "/api/dashboards/uid/" + url.PathEscape(cfg.dashboardUID)
	var src, cur struct {
		Dashboard map[string]any `json:"dashboard"`
	}
	if err := cfg.do(ctx, http.MethodGet, path, grafanaMainOrg, nil, &src); err != nil {
		return err
	}
	err := cfg.do(ctx, http.MethodGet, path, org, nil, &cur)
	if err != nil && !isGrafanaStatus(err, http.StatusNotFound) {
		return err
	}
	for _, d := range []map[string]any{src.Dashboard, cur.Dashboard} {
		delete(d, "id")
		delete(d, "version")
	}
	if err == nil && reflect.DeepEqual(src.Dashboard, cur.Dashboard) {
		return nil
	}
	return cfg.do(ctx, http.MethodPost, "/api/dashboards/db", org, map[string]any{"dashboard": src.Dashboard, "overwrite": true}, nil)
}

// ensureGrafanaUser makes login a Viewer of org, with org as its default. Its password is
// random and thrown away: the user only ever signs in through Caddy's Remote-User header.
func ensureGrafanaUser(ctx context.Context, cfg grafanaConfig, org int, login string) error {
	var user struct {
		ID int `json:"id"`
	}
	err := cfg.do(ctx, http.MethodGet, "/api/users/lookup?loginOrEmail="+url.QueryEscape(login), 0, nil, &user)
	if isGrafanaStatus(err, http.StatusNotFound) {
		pw := make([]byte, 32)
		if _, err := rand.Read(pw); err != nil {
			return err
		}
		err = cfg.do(ctx, http.MethodPost, "/api/admin/users", 0,
			map[string]any{"name": login, "login": login, "password": hex.EncodeToString(pw), "OrgId": org}, &user)
	}
	if err != nil {
		return err
	}
	viewer := map[string]string{"loginOrEmail": login, "role": "Viewer"}
	err = cfg.do(ctx, http.MethodPost, fmt.Sprintf("/api/orgs/%d/users", org), 0, viewer, nil)
	if isGrafanaStatus(err, http.StatusConflict) {
		err = cfg.do(ctx, http.MethodPatch, fmt.Sprintf("/api/orgs/%d/users/%d", org, user.ID), 0, map[string]string{"role": "Viewer"}, nil)
	}
	if err != nil {
		return err
	}
	return cfg.do(ctx, http.MethodPost, fmt.Sprintf("/api/users/%d/using/%d", user.ID, org), 0, nil, nil)
}

// deleteGrafanaTenant removes a deleted namespace's org and user. Failures are logged only.
func deleteGrafanaTenant(app core.App, org int, namespaceID string) {
	cfg, ok := loadGrafanaConfig(app)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := cfg.do(ctx, http.MethodDelete, "/api/orgs/"+strconv.Itoa(org), 0, nil, nil); err != nil && !isGrafanaStatus(err, http.StatusNotFound) {
		app.Logger().Error("monitoring: deleting grafana org failed", "namespace", namespaceID, "org", org, "error", err)
	}
	var user struct {
		ID int `json:"id"`
	}
	err := cfg.do(ctx, http.MethodGet, "/api/users/lookup?loginOrEmail="+url.QueryEscape(grafanaLogin(namespaceID)), 0, nil, &user)
	if err == nil {
		err = cfg.do(ctx, http.MethodDelete, "/api/admin/users/"+strconv.Itoa(user.ID), 0, nil, nil)
	}
	if err != nil && !isGrafanaStatus(err, http.StatusNotFound) {
		app.Logger().Error("monitoring: deleting grafana user failed", "namespace", namespaceID, "error", err)
	}
}
