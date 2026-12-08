package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestSplitStoragePrice(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	col, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		t.Fatal(err)
	}
	old := core.NewRecord(col)
	old.Set("key", "credits.per_mb_hour")
	old.Set("scope", "global")
	old.Set("value", 1234)
	if err := app.Save(old); err != nil {
		t.Fatal(err)
	}
	if err := splitStoragePrice(app); err != nil {
		t.Fatal(err)
	}
	if _, err := app.FindFirstRecordByData("platform_config", "key", "credits.per_mb_hour"); err == nil {
		t.Error("the old key is still there")
	}
	for _, key := range []string{"storage.disk_per_mb_hour", "storage.s3_per_mb_hour"} {
		r, err := app.FindFirstRecordByData("platform_config", "key", key)
		if err != nil || r.GetString("value") != "1234" {
			t.Errorf("%s: %v %v", key, r, err)
		}
	}
}

func TestSplitStoragePriceKeepsAPriceAlreadySet(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	col, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]int{"credits.per_mb_hour": 75, "storage.s3_per_mb_hour": 115} {
		r := core.NewRecord(col)
		r.Set("key", key)
		r.Set("scope", "global")
		r.Set("value", value)
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
	}
	if err := splitStoragePrice(app); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"storage.disk_per_mb_hour": "75", "storage.s3_per_mb_hour": "115"} {
		r, err := app.FindFirstRecordByData("platform_config", "key", key)
		if err != nil || r.GetString("value") != want {
			t.Errorf("%s: %v %v, want %s", key, r, err, want)
		}
	}
	if _, err := app.FindFirstRecordByData("platform_config", "key", "credits.per_mb_hour"); err == nil {
		t.Error("the old key is still there")
	}
}
