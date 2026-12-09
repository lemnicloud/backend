package platform

import (
	"encoding/json"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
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

func TestRealtimeServiceLabelsNeedFields(t *testing.T) {
	event := func(context, fields string) *core.RecordEnrichEvent {
		return &core.RecordEnrichEvent{RequestInfo: &core.RequestInfo{Context: context, Query: map[string]string{"fields": fields}}}
	}
	cases := []struct {
		name  string
		event *core.RecordEnrichEvent
		want  bool
	}{
		{"realtime minimal fields", event(core.RequestInfoContextRealtime, "id,namespace,parent"), false},
		{"realtime url", event(core.RequestInfoContextRealtime, "id,url"), true},
		{"realtime wildcard", event(core.RequestInfoContextRealtime, "*"), true},
		{"realtime no fields", event(core.RequestInfoContextRealtime, ""), true},
		{"normal request", event(core.RequestInfoContextDefault, "id,namespace"), true},
	}
	for _, tc := range cases {
		if got := realtimeWantsServiceLabels(tc.event); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestServiceResponsesCarryPublicURL(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	token := userToken(t, app, "erin")
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	url := func() string {
		t.Helper()
		var got struct{ URL *string }
		raw := activityCall(t, app, token, "GET", "/api/collections/services/records/"+svc.Id, "", 200)
		if err := json.Unmarshal(raw, &got); err != nil || got.URL == nil {
			t.Fatalf("no url field: %s", raw)
		}
		return *got.URL
	}
	if got, want := url(), "https://hello."+ns.GetString("slug")+".apps.test"; got != want {
		t.Fatalf("url in the test region = %q, want %q", got, want)
	}
	setConfig(t, app, "services.domain", "apps.example.net")
	if got, want := url(), "https://hello."+ns.GetString("slug")+".apps.example.net"; got != want {
		t.Fatalf("url = %q, want %q", got, want)
	}
	svc.Set("type", "worker")
	if err := app.UnsafeWithoutHooks().Save(svc); err != nil {
		t.Fatal(err)
	}
	if got := url(); got != "" {
		t.Fatalf("worker url = %q", got)
	}
}
