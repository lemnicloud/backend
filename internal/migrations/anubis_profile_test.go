package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"slices"
	"testing"
)

func TestAnubisProfileMigrationPreservesSelections(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	// Reconstruct the schema/data from the preceding boolean-setting migration.
	if err = app.RunInTransaction(rollbackAnubisProfile); err != nil {
		t.Fatal(err)
	}
	ip, err := app.FindFirstRecordByData("edge_configs", "kind", "crowdsec_ip")
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range []dbx.Params{
		{"id": "anubisenabled01", "name": "enabled", "type": "web", "anubis_enabled": true, "edge_configs": "[\"" + ip.Id + "\"]"},
		{"id": "anubisdisabled1", "name": "disabled", "type": "web", "anubis_enabled": false, "edge_configs": "[\"" + ip.Id + "\"]"},
	} {
		if _, err = app.DB().Insert("services", row).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	if err = app.RunInTransaction(migrateAnubisProfile); err != nil {
		t.Fatal(err)
	}
	profile, err := app.FindFirstRecordByData("edge_configs", "kind", "anubis")
	if err != nil {
		t.Fatal(err)
	}
	if profile.GetBool("default_enabled") {
		t.Fatal("migration enabled Anubis by default")
	}
	for _, id := range []string{"anubisenabled01", "anubisdisabled1"} {
		svc, err := app.FindRecordById("services", id)
		if err != nil {
			t.Fatal(err)
		}
		ids := svc.GetStringSlice("edge_configs")
		if !slices.Contains(ids, ip.Id) || slices.Contains(ids, profile.Id) != (id == "anubisenabled01") {
			t.Fatalf("changed protection selections: %v", ids)
		}
		if svc.Collection().Fields.GetByName("anubis_enabled") != nil {
			t.Fatal("legacy service field retained")
		}
	}
	if err = app.RunInTransaction(migrateAnubisProfile); err != nil {
		t.Fatal(err)
	}
	profiles, err := app.FindAllRecords("edge_configs", dbx.HashExp{"kind": "anubis"})
	if err != nil || len(profiles) != 1 {
		t.Fatal("duplicate profile", err)
	}
	if err = app.RunInTransaction(func(tx core.App) error { return rollbackAnubisProfile(tx) }); err != nil {
		t.Fatal(err)
	}
	enabled, _ := app.FindRecordById("services", "anubisenabled01")
	disabled, _ := app.FindRecordById("services", "anubisdisabled1")
	if !enabled.GetBool("anubis_enabled") || disabled.GetBool("anubis_enabled") || !slices.Contains(enabled.GetStringSlice("edge_configs"), ip.Id) {
		t.Fatal("rollback lost protection settings")
	}
}
