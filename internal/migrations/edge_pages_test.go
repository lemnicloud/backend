package migrations

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func edgePageValue(t *testing.T, app core.App, key string) string {
	t.Helper()
	r, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", map[string]any{"k": key})
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	var s string
	if err := json.Unmarshal([]byte(r.GetString("value")), &s); err != nil {
		t.Fatalf("%s is not a JSON string: %v", key, err)
	}
	return s
}

func TestEdgePagesSeeded(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	for key := range edgePages {
		page := edgePageValue(t, app, key)
		if !strings.HasPrefix(page, "<!doctype html>") || !strings.Contains(page, "</html>") {
			t.Errorf("%s is not a full page", key)
		}
		for _, banned := range []string{"<script", "src=", "url(", "@import", `<link`, `\{`, `\}`, "{http.", "{env.", "{file.", "{system.", "{time."} {
			if strings.Contains(page, banned) {
				t.Errorf("%s contains %q", key, banned)
			}
		}
	}
}

func TestEdgePagesKeepAPageAlreadySetAndGoDown(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	if err := edgePagesDown(app); err != nil {
		t.Fatal(err)
	}
	for key := range edgePages {
		if _, err := app.FindFirstRecordByData("platform_config", "key", key); err == nil {
			t.Errorf("%s is still there after down", key)
		}
	}
	col, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		t.Fatal(err)
	}
	own := core.NewRecord(col)
	own.Set("key", "edge.page_not_found")
	own.Set("scope", "global")
	own.Set("value", "<p>ours</p>")
	if err := app.Save(own); err != nil {
		t.Fatal(err)
	}
	if err := edgePagesUp(app); err != nil {
		t.Fatal(err)
	}
	if got := edgePageValue(t, app, "edge.page_not_found"); got != "<p>ours</p>" {
		t.Errorf("an operator's page was replaced: %q", got)
	}
	if got := edgePageValue(t, app, "edge.page_unavailable"); got != edgePageUnavailable {
		t.Error("the missing page was not seeded")
	}
}
