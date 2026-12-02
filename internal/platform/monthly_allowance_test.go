package platform

import (
	"net/http"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestMonthlyAllowanceRollover(t *testing.T) {
	app := newApp(t)
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "existing", "kind": "shared", "credits": -30})
	setConfig(t, app, monthlyAllowanceKey, 100)
	currentMonth := time.Now().UTC().Format("2006-01")
	newNamespace := mustCreate(t, app, "namespaces", map[string]any{"slug": "new-project", "kind": "shared", "credits": 10})
	if newNamespace.GetString("allowance_month") != currentMonth || availableCredits(newNamespace) != 110 {
		t.Fatalf("new namespace allowance = %v, month = %q", newNamespace.GetFloat("allowance_credit"), newNamespace.GetString("allowance_month"))
	}
	override := mustCreate(t, app, "namespaces", map[string]any{"slug": "override", "kind": "shared", "monthly_allowance_credit": 200})
	disabled := mustCreate(t, app, "namespaces", map[string]any{"slug": "disabled", "kind": "shared", "monthly_allowance_credit": -1})
	system := mustCreate(t, app, "namespaces", map[string]any{"slug": "infra", "kind": "system"})
	if availableCredits(override) != 200 || availableCredits(disabled) != 0 || availableCredits(system) != 0 {
		t.Fatal("namespace override, opt-out, or system exemption was ignored")
	}
	start := time.Date(2026, time.November, 15, 0, 0, 0, 0, time.UTC)
	nextMonth := time.Date(2026, time.December, 1, 7, 0, 0, 0, time.FixedZone("Jakarta", 7*60*60))
	tick := func(now time.Time) {
		t.Helper()
		if err := chargeCredits(app, now); err != nil {
			t.Fatal(err)
		}
	}
	check := func(credits, allowance float64, month string) *core.Record {
		t.Helper()
		fresh, err := app.FindRecordById("namespaces", ns.Id)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.GetFloat("credits") != credits || fresh.GetFloat("allowance_credit") != allowance || fresh.GetString("allowance_month") != month {
			t.Fatalf("balance = %v + %v, month = %q; want %v + %v, %q", fresh.GetFloat("credits"), fresh.GetFloat("allowance_credit"), fresh.GetString("allowance_month"), credits, allowance, month)
		}
		return fresh
	}
	tick(start)
	fresh := check(0, 70, "2026-11")
	debitNamespaceCredits(app, fresh, 60, start)
	if err := app.Save(fresh); err != nil {
		t.Fatal(err)
	}
	setConfig(t, app, monthlyAllowanceKey, 150)
	tick(nextMonth.Add(-5 * time.Minute))
	check(0, 10, "2026-11")
	tick(nextMonth)
	tick(nextMonth.Add(5 * time.Minute))
	fresh = check(0, 150, "2026-12")
	fresh.Set("monthly_allowance_credit", -1)
	if err := app.Save(fresh); err != nil {
		t.Fatal(err)
	}
	tick(nextMonth.AddDate(0, 1, 0))
	check(0, 0, "2026-12")
}

func TestMonthlyAllowanceFieldsAreProtected(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, monthlyAllowanceKey, 100)
	if _, err := newUser(t, app, "alice"); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "alice")
	body := `{"slug":"project","kind":"shared","monthly_allowance_credit":500,"allowance_credit":999,"allowance_month":"2099-01"}`
	base := "/api/collections/namespaces/records"
	activityCall(t, app, token, http.MethodPost, base, body, 200)
	ns, err := app.FindFirstRecordByData("namespaces", "slug", "project")
	if err != nil {
		t.Fatal(err)
	}
	assertFields := func(override float64) {
		t.Helper()
		fresh, err := app.FindRecordById("namespaces", ns.Id)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.GetFloat("monthly_allowance_credit") != override || fresh.GetFloat("allowance_credit") != 100 || fresh.GetString("allowance_month") != time.Now().UTC().Format("2006-01") {
			t.Fatalf("override = %v, allowance = %v, month = %q", fresh.GetFloat("monthly_allowance_credit"), fresh.GetFloat("allowance_credit"), fresh.GetString("allowance_month"))
		}
	}
	assertFields(0)
	patch := `{"monthly_allowance_credit":500,"allowance_credit":999,"allowance_month":"2099-01"}`
	activityCall(t, app, token, http.MethodPatch, base+"/"+ns.Id, patch, 200)
	assertFields(0)
	activityCall(t, app, superuserToken(t, app), http.MethodPatch, base+"/"+ns.Id, patch, 200)
	assertFields(500)
	events, err := app.FindAllRecords("activity_events", dbx.HashExp{"namespace": ns.Id, "action": "namespace.updated"})
	if err != nil || len(events) != 1 {
		t.Fatalf("namespace allowance updates logged = %d, error = %v", len(events), err)
	}
	if actor := events[0].GetString("actor_kind"); actor != "operator" {
		t.Fatalf("allowance update actor = %q", actor)
	}
}
