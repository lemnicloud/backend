package migrations

import (
	"encoding/json"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func landingDemoValue(t *testing.T, app core.App, key string) (string, bool) {
	t.Helper()
	r, err := app.FindFirstRecordByFilter("platform_config", "key = {:key} && scope = 'global'", dbx.Params{"key": key})
	if err != nil {
		return "", false
	}
	var s string
	if err := json.Unmarshal([]byte(r.GetString("value")), &s); err != nil {
		t.Fatalf("%s: value is not a JSON string: %s", key, r.GetString("value"))
	}
	return s, true
}

func TestLandingDemoSeedsAndKeepsOperatorValues(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	// The test app has already run every migration.
	for _, d := range landingDemoDefaults {
		got, ok := landingDemoValue(t, app, d.key)
		if !ok || got != d.value {
			t.Errorf("%s: got %q, want the seeded value", d.key, got)
		}
	}
	if got, _ := landingDemoValue(t, app, "services.demo.build_script"); got != "bun add elysia@rc" {
		t.Errorf("build script: %q", got)
	}

	// An operator changes the entrypoint; rolling back keeps it and removes the rest.
	r, err := app.FindFirstRecordByFilter("platform_config", "key = 'services.demo.entrypoint'")
	if err != nil {
		t.Fatal(err)
	}
	r.Set("value", json.RawMessage(`"bun run server.ts"`))
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	if err := landingDemoDown(app); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("platform_config", dbx.Like("key", "services.demo.")); n != 1 {
		t.Fatalf("after down: %d demo keys, want only the operator's entrypoint", n)
	}

	// Running up again fills the gaps and leaves the operator's value alone.
	if err := landingDemoUp(app); err != nil {
		t.Fatal(err)
	}
	if got, _ := landingDemoValue(t, app, "services.demo.entrypoint"); got != "bun run server.ts" {
		t.Errorf("entrypoint overwritten: %q", got)
	}
	if got, _ := landingDemoValue(t, app, "services.demo.source_code"); got != landingDemoSource {
		t.Error("source code not seeded again")
	}
}
