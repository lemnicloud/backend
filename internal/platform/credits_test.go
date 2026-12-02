package platform

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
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
	setConfig(t, app, monthlyAllowanceKey, 1)
	if err := resetMonthlyAllowances(app); err != nil {
		t.Fatal(err)
	}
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
	if ns.GetFloat("credits") != 9 || ns.GetFloat("allowance_credit") != 0 || ns.GetString("credits_hour") != "2026-11-04T18" || later.GetFloat("credits") != 10 || later.GetFloat("allowance_credit") != 1 {
		t.Fatalf("credits=%v hour=%s later=%v", ns.GetFloat("credits"), ns.GetString("credits_hour"), later.GetFloat("credits"))
	}
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if ns.GetFloat("credits") != 9 || ns.GetFloat("allowance_credit") != 0 || calls != 1 {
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
	if later.GetFloat("credits") != 9 || later.GetString("credits_hour") != "2026-11-04T18" || ns.GetFloat("credits") != 9 {
		t.Fatalf("later=%v hour=%s first=%v", later.GetFloat("credits"), later.GetString("credits_hour"), ns.GetFloat("credits"))
	}
	if gotQuery != creditUsageQueryFor([]string{later.Id}) {
		t.Fatalf("query at :15 = %s", gotQuery)
	}
}

func TestServiceCreditForecast(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, monthlyAllowanceKey, 50000)
	user, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err := resetMonthlyAllowances(app); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	tier := mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 50000})
	same := mustCreate(t, app, "tiers", map[string]any{"name": "ax1b", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 50000})
	free := mustCreate(t, app, "tiers", map[string]any{"name": "free", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "none", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id}, "enabled": true})
	fields := func(name, tierID string, cells int) map[string]any {
		return map[string]any{"namespace": ns.Id, "name": name, "type": "web", "repo_url": "https://git.example.com/hello.git", "runtime": rt.Id, "entrypoint": "./bin/hello", "tier": tierID, "cell_count": cells}
	}
	first := mustCreate(t, app, "services", fields("one", tier.Id, 1))
	if _, err := create(t, app, "services", fields("two", tier.Id, 1)); err == nil || !strings.Contains(err.Error(), "at least $0.0001 in your balance") {
		t.Fatalf("second service: %v", err)
	}
	ns.Set("allowance_credit", 0)
	ns.Set("credits", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	first, _ = app.FindRecordById("services", first.Id)
	first.Set("cell_count", 0)
	if err := app.Save(first); err != nil {
		t.Fatalf("scaling to zero while over budget: %v", err)
	}
	if _, err := create(t, app, "services", fields("gift", free.Id, 1)); err != nil {
		t.Fatalf("free tier: %v", err)
	}
	ns.Set("credits", 50000)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	first, _ = app.FindRecordById("services", first.Id)
	first.Set("cell_count", 1)
	if err := app.Save(first); err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", 40000) // 4 credits, one service still costs 5 an hour
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	first, _ = app.FindRecordById("services", first.Id)
	first.Set("tier", same.Id)
	if err := app.Save(first); err == nil || !strings.Contains(err.Error(), "at least $0.00005 in your balance") {
		t.Fatalf("same price tier: %v", err)
	}
	first, _ = app.FindRecordById("services", first.Id)
	first.Set("entrypoint", "./bin/other")
	if err := app.Save(first); err != nil {
		t.Fatalf("unrelated save: %v", err)
	}
}

func TestCreditsStopPaidCells(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	tier.Set("credits_per_hour", 50000)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("credits", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	running := func() int {
		t.Helper()
		n, _ := app.CountRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		return int(n)
	}
	if running() != 1 {
		t.Fatalf("cells before the stop: %d", running())
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("credits", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	if svc.GetInt("cell_count") != 1 || running() != 0 {
		t.Fatalf("cell_count=%d running=%d", svc.GetInt("cell_count"), running())
	}
	// A cell marked running again is stopped by the five-minute sweep, without a balance save.
	cells, _ := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id})
	cells[0].Set("desired_state", "running")
	if err := app.Save(cells[0]); err != nil {
		t.Fatal(err)
	}
	if err := stopOverdrawnNamespaces(app); err != nil {
		t.Fatal(err)
	}
	if running() != 0 {
		t.Fatal("sweep left a paid cell running")
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("monthly_allowance_credit", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if err := resetMonthlyAllowances(app); err != nil {
		t.Fatal(err)
	}
	if running() != 1 {
		t.Fatalf("balance of zero should run again, running=%d", running())
	}
	tier, _ = app.FindRecordById("tiers", svc.GetString("tier"))
	tier.Set("credits_per_hour", 0)
	if err := app.Save(tier); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("credits", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if running() != 1 {
		t.Fatal("a free tier should keep running")
	}
}

func TestChargeCreditsFlag(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	ns.Set("credits", 1)
	ns.Set("credits_minute", 15)
	ns.Set("credits_hour", time.Now().UTC().Format("2006-01-02T15"))
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 4})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[`+
			`{"metric":{"namespace_id":"%s","tier":"ax1","service":"hello"},"value":[1,"1"]}`+
			`]}}`, ns.Id)
	}))
	defer srv.Close()
	if _, err := create(t, app, "platform_config", map[string]any{"key": "monitoring.datasource_url", "scope": "global", "value": srv.URL}); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("charge_credits", true)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	if ns.GetBool("charge_credits") || ns.GetFloat("credits") != -3 {
		t.Fatalf("charged=%v credits=%v", ns.GetBool("charge_credits"), ns.GetFloat("credits"))
	}
}

func TestChargeStorage(t *testing.T) {
	app := newApp(t)
	if _, err := create(t, app, "platform_config", map[string]any{"key": storageS3PriceKey, "scope": "global", "value": -1}); err == nil {
		t.Fatal("a negative storage price was saved")
	}
	user, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	ns.Set("credits", 5000)
	ns.Set("credits_minute", 0)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query().Get("query")
		var value string
		switch {
		case strings.Contains(q, `storage_type=~"s3_.*"`):
			value = "3145728" // 3 MB
		case strings.Contains(q, "angelcloud_volume_used_bytes"):
			value = "204800" // 200 KB, which rounds up to 1 MB
		default:
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"vector","result":[]}}`)
			return
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"namespace_id":"%s"},"value":[1,"%s"]}]}}`, ns.Id, value)
	}))
	defer srv.Close()
	if _, err := create(t, app, "platform_config", map[string]any{"key": "monitoring.datasource_url", "scope": "global", "value": srv.URL}); err != nil {
		t.Fatal(err)
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": storageDiskPriceKey, "scope": "global", "value": 1000}); err != nil {
		t.Fatal(err)
	}
	if _, err := create(t, app, "platform_config", map[string]any{"key": storageS3PriceKey, "scope": "global", "value": 500}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 4, 18, 0, 0, 0, time.UTC)
	if err := chargeCredits(app, now); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	// Disk: 200 KB rounds up to 1 MB at 1000. S3: 3 MB at 500.
	if ns.GetFloat("credits") != 2500 {
		t.Fatalf("credits=%v", ns.GetFloat("credits"))
	}

	// Settings prices the sizes now: 1 MB of volume plus 200 KB of repository is 2 MB of disk,
	// and a volume with S3 on is 1 MB of S3.
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	runner := mustCreate(t, app, "runners", map[string]any{"name": "vm1", "pool": pool.Id, "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	runner.Set("last_heartbeat", time.Now().UTC())
	runner.Set("repo_usage", map[string]any{ns.Id: map[string]any{"used": 204800}})
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "data", "pool": pool.Id, "size_mb": 1, "used_bytes": 1048576})
	mustCreate(t, app, "volumes", map[string]any{"namespace": ns.Id, "name": "bucket", "pool": pool.Id, "size_mb": 1, "used_bytes": 1048576, "s3": true})
	u, err := namespaceUsage(app, ns.Id, "", "")
	if err != nil || u.CreditsPerHour != 2500 || u.StorageCreditsPerHour != 2500 {
		t.Fatalf("hourly rate = %v storage = %v, %v", u.CreditsPerHour, u.StorageCreditsPerHour, err)
	}
}

func TestVolumeCreateNeedsCredits(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "erin")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil || ns.GetFloat("credits") != 0 {
		t.Fatal("expected a new namespace at zero")
	}
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	// Users can only place volumes in a pool with a public tier.
	mustCreate(t, app, "tiers", map[string]any{"name": "ax1", "pool": pool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true, "credits_per_hour": 4})
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	body := fmt.Sprintf(`{"namespace":"%s","name":"data","pool":"%s","size_mb":1024}`, ns.Id, pool.Id)
	res := jsonRequest(t, srv.URL, "POST", "/api/collections/volumes/records", token, body)
	if res.status != 400 || !strings.Contains(string(res.body), "Add credits before creating a volume.") {
		t.Fatalf("zero balance: %d %s", res.status, res.body)
	}
	ns.Set("credits", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	res = jsonRequest(t, srv.URL, "POST", "/api/collections/volumes/records", token, body)
	if strings.Contains(string(res.body), "Add credits before creating a volume.") {
		t.Fatalf("a balance above zero was refused: %d %s", res.status, res.body)
	}
}

// charge_credits is an operator switch: superusers see it, members' responses don't.
func TestChargeCreditsHidden(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "hidden-switch")
	if err != nil {
		t.Fatal(err)
	}
	ns, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	path := "/api/collections/namespaces/records/" + ns.Id
	member := string(activityCall(t, app, userToken(t, app, "hidden-switch"), "GET", path, "", 200))
	if strings.Contains(member, "charge_credits") {
		t.Fatalf("a member saw charge_credits: %s", member)
	}
	operator := string(activityCall(t, app, superuserToken(t, app), "GET", path, "", 200))
	if !strings.Contains(operator, `"charge_credits":false`) {
		t.Fatalf("a superuser didn't see charge_credits: %s", operator)
	}
}
