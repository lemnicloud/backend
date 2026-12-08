package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestBuildLimitsDefaultsKeepOperatorValues(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if err := buildLimitsDown(app); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindCollectionByNameOrId("namespaces")
	if ns.Fields.GetByName("limit_build_mb") != nil || ns.Fields.GetByName("limit_build_seconds") != nil {
		t.Fatal("down left the fields")
	}
	col, _ := app.FindCollectionByNameOrId("platform_config")
	r := core.NewRecord(col)
	r.Set("key", "namespaces.limit_build_mb")
	r.Set("scope", "global")
	r.Set("value", 0)
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := buildLimitsUp(app); err != nil {
		t.Fatal(err)
	}
	ns, _ = app.FindCollectionByNameOrId("namespaces")
	for _, f := range []string{"limit_build_seconds", "limit_build_mb"} {
		if ns.Fields.GetByName(f) == nil {
			t.Errorf("missing field %s", f)
		}
	}
	for key, want := range map[string]string{"namespaces.limit_build_seconds": "300", "namespaces.limit_build_mb": "0"} {
		r, err := app.FindFirstRecordByData("platform_config", "key", key)
		if err != nil || r.GetString("value") != want {
			t.Errorf("%s: %v %v, want %s", key, r, err, want)
		}
	}
	if err := buildLimitsDown(app); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("platform_config", dbx.Like("key", "namespaces.limit_build_%")); n != 0 {
		t.Error("down left the defaults")
	}
}
