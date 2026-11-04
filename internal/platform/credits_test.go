package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestChargeCredits(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	ns.Set("credits", 10)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 4})

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query().Get("query")
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"namespace_id":"%s","tier":"ax1","service":"hello"},"value":[1,"0.5"]},`+
			`{"metric":{"namespace_id":"%s","tier":"missing","service":"other"},"value":[1,"4"]}`+
			`]}}`, ns.Id, ns.Id)
	}))
	defer srv.Close()
	if _, err := create(t, app, "platform_config", map[string]any{"key": "monitoring.datasource_url", "scope": "global", "value": srv.URL}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 4, 18, 0, 0, 0, time.UTC)
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	if gotQuery != creditUsageQuery {
		t.Fatalf("query = %s", gotQuery)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	// 0.5 cells times 4 credits per hour. The unknown tier adds nothing.
	if ns.GetFloat("credits") != 8 || ns.GetString("credits_hour") != "2026-11-04T18" {
		t.Fatalf("credits=%v hour=%s", ns.GetFloat("credits"), ns.GetString("credits_hour"))
	}
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if ns.GetFloat("credits") != 8 {
		t.Fatalf("charged twice: %v", ns.GetFloat("credits"))
	}
}
