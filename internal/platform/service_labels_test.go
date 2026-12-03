package platform

import (
	"encoding/json"
	"testing"
)

func TestServiceResponsesCarryRuntimeAndTierNames(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	token := userToken(t, app, "erin")
	runtime, _ := app.FindRecordById("runtimes", svc.GetString("runtime"))
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	check := func(raw []byte) {
		t.Helper()
		var got struct {
			Runtime     string `json:"runtime"`
			RuntimeName string `json:"runtime_name"`
			Tier        string `json:"tier"`
			TierName    string `json:"tier_name"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.Runtime != runtime.Id || got.Tier != tier.Id {
			t.Fatalf("IDs changed: %s", raw)
		}
		if got.RuntimeName != runtime.GetString("name") || got.TierName != tier.GetString("name") || got.RuntimeName == "" || got.TierName == "" {
			t.Fatalf("names missing: %s", raw)
		}
	}
	check(activityCall(t, app, token, "GET", "/api/collections/services/records/"+svc.Id, "", 200))
	var page struct{ Items []json.RawMessage }
	raw := activityCall(t, app, token, "GET", "/api/collections/services/records", "", 200)
	if json.Unmarshal(raw, &page) != nil || len(page.Items) == 0 {
		t.Fatalf("no services listed: %s", raw)
	}
	check(page.Items[0])
}
