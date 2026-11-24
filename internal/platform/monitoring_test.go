package platform

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/golang-jwt/jwt/v5"
)

func TestMonitoringDashboardJWT(t *testing.T) {
	app := newApp(t)
	service, _, _ := deployFixture(t, app, 1)
	owner, err := app.FindFirstRecordByData("users", "handle", "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindRecordById("namespaces", service.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("grafana_org_id", 42)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}

	const publicURL = "https://monitor.example.com"
	const secret = "a dedicated test JWT signing key"
	for key, value := range map[string]string{
		"monitoring.public_url":       publicURL,
		monitoringJWTSecretKey:        secret,
		"monitoring.grafana_url":      "http://127.0.0.1:4000",
		"monitoring.grafana_user":     "admin",
		"monitoring.grafana_password": "password",
		"monitoring.datasource_url":   "http://127.0.0.1:8428",
		"monitoring.dashboard_uid":    "service-dashboard",
	} {
		setConfig(t, app, key, value)
	}

	// Reuse a provisioned Grafana namespace so the test needs no Grafana server.
	p := &Platform{monitoringSetup: map[string]*grafanaSetup{ns.Id: {done: time.Now()}}}
	request := httptest.NewRequest(http.MethodGet, "/api/monitoring/services/"+service.Id+"?theme=light", nil)
	request.SetPathValue("id", service.Id)
	res := httptest.NewRecorder()
	e := &core.RequestEvent{App: app, Event: router.Event{Request: request, Response: res}, Auth: owner}
	if err := p.monitoringDashboardURL(e); err != nil {
		t.Fatal(err)
	}
	var result struct{ URL string }
	if err := json.Unmarshal(res.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	dashboard, err := url.Parse(result.URL)
	if err != nil {
		t.Fatal(err)
	}
	query := dashboard.Query()
	rawToken := query.Get("token")
	if res.Code != http.StatusOK || res.Header().Get("Cache-Control") != "no-store" || res.Header().Get("Set-Cookie") != "" ||
		dashboard.Host != "monitor.example.com" || dashboard.Path != "/d/service-dashboard/angelcloud-service" ||
		query.Get("orgId") != "42" || query.Get("var-service_id") != service.Id || query.Get("theme") != "light" || rawToken == "" {
		t.Fatal("expected an uncached direct dashboard URL with the service and a JWT")
	}

	outsider, err := newUser(t, app, "alice")
	if err != nil {
		t.Fatal(err)
	}
	e.Auth = outsider
	var apiErr *router.ApiError
	if err := p.monitoringDashboardURL(e); !errors.As(err, &apiErr) || apiErr.Status != http.StatusForbidden {
		t.Fatalf("non-reader got %v, want 403", err)
	}

	sign := func(key string, expires *jwt.NumericDate) string {
		t.Helper()
		claims := monitoringClaims{Namespace: ns.Id, RegisteredClaims: jwt.RegisteredClaims{ExpiresAt: expires}}
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(key))
		if err != nil {
			t.Fatal(err)
		}
		return token
	}

	for _, tc := range []struct {
		name, requestURL, referrer string
		allowed                    bool
	}{
		{"dashboard", dashboard.RequestURI(), "", true},
		{"API referrer", "/api/ds/query", result.URL, true},
		{"request takes precedence", dashboard.RequestURI(), publicURL + "/d/other?token=invalid", true},
		{"invalid request never falls back", "/d/service-dashboard?token=invalid", result.URL, false},
		{"absent", "/api/ds/query", "", false},
		{"foreign referrer", "/api/ds/query", "https://foreign.example.com?token=" + rawToken, false},
		{"duplicate", dashboard.RequestURI() + "&token=" + rawToken, "", false},
		{"expired", "/?token=" + sign(secret, jwt.NewNumericDate(time.Now().Add(-time.Minute))), "", false},
		{"missing expiry", "/?token=" + sign(secret, nil), "", false},
		{"invalid signature", "/?token=" + sign(strings.Repeat("0", 32), jwt.NewNumericDate(time.Now().Add(time.Hour))), "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, "/api/monitoring/verify", nil)
			request.Header.Set(monitoringURLHeader, tc.requestURL)
			request.Header.Set(monitoringReferrerHeader, tc.referrer)
			res := httptest.NewRecorder()
			err := p.verifyMonitoring(&core.RequestEvent{App: app, Event: router.Event{Request: request, Response: res}})
			if tc.allowed {
				if err != nil || res.Code != http.StatusOK || res.Header().Get("Remote-User") != grafanaLogin(ns.Id) {
					t.Fatalf("verification returned %d, %v", res.Code, err)
				}
			} else {
				var apiErr *router.ApiError
				if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || res.Header().Get("Remote-User") != "" {
					t.Fatalf("verification returned %v, want 401 without a Grafana identity", err)
				}
			}
		})
	}
}

func TestUserTimezone(t *testing.T) {
	for value, want := range map[string]string{"": "utc", "UTC": "utc", "Asia/Jakarta": "Asia/Jakarta"} {
		if got := grafanaTimezone(value); got != want {
			t.Errorf("grafanaTimezone(%q) = %q, want %q", value, got, want)
		}
		if !validTimezone(value) {
			t.Errorf("%q refused", value)
		}
	}
	for _, value := range []string{"Local", "Mars/Olympus", "../../etc/passwd", "Asia/Jakarta&from=now-1y"} {
		if validTimezone(value) {
			t.Errorf("%q accepted", value)
		}
	}
	app := newApp(t)
	u, err := newUser(t, app, "tzuser")
	if err != nil {
		t.Fatal(err)
	}
	u.Set("timezone", "Mars/Olympus")
	if err := app.Save(u); err == nil {
		t.Fatal("saved an unknown time zone")
	}
	u.Set("timezone", "Asia/Jakarta")
	if err := app.Save(u); err != nil {
		t.Fatal(err)
	}
}
