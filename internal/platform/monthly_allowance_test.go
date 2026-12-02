package platform

import (
	"net/http"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestMonthlyAllowanceReset(t *testing.T) {
	app := newApp(t)
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "existing", "kind": "shared", "credits": -30})
	setConfig(t, app, monthlyAllowanceKey, 100)
	newNamespace := mustCreate(t, app, "namespaces", map[string]any{"slug": "new-project", "kind": "shared", "credits": 10})
	if availableCredits(newNamespace) != 10 {
		t.Fatalf("new namespace allowance = %v", newNamespace.GetFloat("allowance_credit"))
	}
	override := mustCreate(t, app, "namespaces", map[string]any{"slug": "override", "kind": "shared", "monthly_allowance_credit": 200})
	disabled := mustCreate(t, app, "namespaces", map[string]any{"slug": "disabled", "kind": "shared", "monthly_allowance_credit": -1})
	system := mustCreate(t, app, "namespaces", map[string]any{"slug": "infra", "kind": "system"})
	reset := func() {
		t.Helper()
		if err := resetMonthlyAllowances(app); err != nil {
			t.Fatal(err)
		}
	}
	check := func(credits, allowance float64) *core.Record {
		t.Helper()
		fresh, err := app.FindRecordById("namespaces", ns.Id)
		if err != nil {
			t.Fatal(err)
		}
		if fresh.GetFloat("credits") != credits || fresh.GetFloat("allowance_credit") != allowance {
			t.Fatalf("balance = %v + %v, want %v + %v", fresh.GetFloat("credits"), fresh.GetFloat("allowance_credit"), credits, allowance)
		}
		return fresh
	}
	reset()
	for id, want := range map[string]float64{newNamespace.Id: 110, override.Id: 200, disabled.Id: 0, system.Id: 0} {
		fresh, err := app.FindRecordById("namespaces", id)
		if err != nil {
			t.Fatal(err)
		}
		if got := availableCredits(fresh); got != want {
			t.Errorf("%s balance = %v, want %v", fresh.GetString("slug"), got, want)
		}
	}
	fresh := check(0, 70)
	debitNamespaceCredits(fresh, 60)
	if err := app.Save(fresh); err != nil {
		t.Fatal(err)
	}
	setConfig(t, app, monthlyAllowanceKey, 150)
	check(0, 10)
	reset()
	fresh = check(0, 150)
	fresh.Set("monthly_allowance_credit", -1)
	if err := app.Save(fresh); err != nil {
		t.Fatal(err)
	}
	reset()
	check(0, 0)
}

func TestMonthlyAllowanceCron(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, monthlyAllowanceKey, 100)
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "project", "kind": "shared"})
	if err := chargeCredits(app, time.Now()); err != nil {
		t.Fatal(err)
	}
	fresh, err := app.FindRecordById("namespaces", ns.Id)
	if err != nil || fresh.GetFloat("allowance_credit") != 0 {
		t.Fatalf("billing should leave the allowance alone: %v", err)
	}
	for _, job := range app.Cron().Jobs() {
		if job.Id() != "resetMonthlyAllowances" {
			continue
		}
		if job.Expression() != "0 0 1 * *" {
			t.Fatalf("reset schedule = %q", job.Expression())
		}
		job.Run()
		fresh, err = app.FindRecordById("namespaces", ns.Id)
		if err != nil || fresh.GetFloat("allowance_credit") != 100 {
			t.Fatalf("monthly cron should grant the allowance: %v", err)
		}
		debitNamespaceCredits(fresh, 100)
		if err := app.Save(fresh); err != nil {
			t.Fatal(err)
		}
		job.Run()
		fresh, err = app.FindRecordById("namespaces", ns.Id)
		if err != nil || fresh.GetFloat("allowance_credit") != 100 {
			t.Fatalf("running the job again should reset the allowance: %v", err)
		}
		return
	}
	t.Fatal("monthly allowance cron is missing")
}

func TestMonthlyAllowanceFieldsAreProtected(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, monthlyAllowanceKey, 100)
	if _, err := newUser(t, app, "alice"); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "alice")
	body := `{"slug":"project","kind":"shared","monthly_allowance_credit":500,"allowance_credit":999}`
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
		if fresh.GetFloat("monthly_allowance_credit") != override || fresh.GetFloat("allowance_credit") != 0 {
			t.Fatalf("override = %v, allowance = %v", fresh.GetFloat("monthly_allowance_credit"), fresh.GetFloat("allowance_credit"))
		}
	}
	assertFields(0)
	patch := `{"monthly_allowance_credit":500,"allowance_credit":999}`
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
