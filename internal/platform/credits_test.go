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
	ns.Set("credits_minute", 0)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	other, err := newUser(t, app, "ada")
	if err != nil {
		t.Fatal(err)
	}
	later, _ := app.FindFirstRecordByData("namespaces", "personal_for", other.Id)
	later.Set("credits", 10)
	later.Set("credits_minute", 15)
	if err := app.Save(later); err != nil {
		t.Fatal(err)
	}
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 4})

	var gotQuery string
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotQuery = r.URL.Query().Get("query")
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"namespace_id":"%s","tier":"ax1","service":"hello"},"value":[1,"0.5"]},`+
			`{"metric":{"namespace_id":"%s","tier":"ax1","service":"hello"},"value":[1,"0.5"]},`+
			`{"metric":{"namespace_id":"%s","tier":"missing","service":"other"},"value":[1,"4"]}`+
			`]}}`, ns.Id, later.Id, ns.Id)
	}))
	defer srv.Close()
	if _, err := create(t, app, "platform_config", map[string]any{"key": "monitoring.datasource_url", "scope": "global", "value": srv.URL}); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 11, 4, 18, 0, 0, 0, time.UTC)
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	if gotQuery != creditUsageQueryFor([]string{ns.Id}) {
		t.Fatalf("query = %s", gotQuery)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	later, _ = app.FindRecordById("namespaces", later.Id)
	// 0.5 cells times 4 credits per hour. The unknown tier adds nothing.
	// The namespace due at :15 is left alone.
	if ns.GetFloat("credits") != 8 || ns.GetString("credits_hour") != "2026-11-04T18" || later.GetFloat("credits") != 10 {
		t.Fatalf("credits=%v hour=%s later=%v", ns.GetFloat("credits"), ns.GetString("credits_hour"), later.GetFloat("credits"))
	}
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if ns.GetFloat("credits") != 8 || calls != 1 {
		t.Fatalf("charged twice: credits=%v calls=%d", ns.GetFloat("credits"), calls)
	}

	// No namespace is due at :05, so VictoriaMetrics is not asked.
	if err := chargeCredits(app, now.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("query at :05, calls=%d", calls)
	}

	if err := chargeCredits(app, now.Add(15*time.Minute)); err != nil {
		t.Fatal(err)
	}
	later, _ = app.FindRecordById("namespaces", later.Id)
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if later.GetFloat("credits") != 8 || later.GetString("credits_hour") != "2026-11-04T18" || ns.GetFloat("credits") != 8 {
		t.Fatalf("later=%v hour=%s first=%v", later.GetFloat("credits"), later.GetString("credits_hour"), ns.GetFloat("credits"))
	}
	if gotQuery != creditUsageQueryFor([]string{later.Id}) {
		t.Fatalf("query at :15 = %s", gotQuery)
	}
}
