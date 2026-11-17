package platform

import (
	"encoding/json"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func trafficFixture(t *testing.T) (core.App, *core.Record, *core.Record, *core.Record, *core.Record) {
	t.Helper()
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	edge.Set("traffic_capabilities", []string{"crowdsec_ip", "appsec"})
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	ip, err := app.FindFirstRecordByData("edge_configs", "kind", "crowdsec_ip")
	if err != nil {
		t.Fatal(err)
	}
	waf, err := app.FindFirstRecordByData("edge_configs", "kind", "appsec")
	if err != nil {
		t.Fatal(err)
	}
	return app, svc, edge, ip, waf
}
func TestServiceTrafficCatalogAndAtomicSelection(t *testing.T) {
	testApp, svc, _ := domainFixture(t)
	svc, _ = testApp.FindRecordById("services", svc.Id)
	edge := kproxyEdge(t, testApp)
	edge.Set("traffic_capabilities", []string{"crowdsec_ip", "appsec"})
	if err := testApp.Save(edge); err != nil {
		t.Fatal(err)
	}
	ip, _ := testApp.FindFirstRecordByData("edge_configs", "kind", "crowdsec_ip")
	waf, _ := testApp.FindFirstRecordByData("edge_configs", "kind", "appsec")
	legacy := mustCreate(t, testApp, "edge_configs", map[string]any{"name": "Old cache", "config": map[string]any{"handler": "headers", "private_canary": "DO_NOT_EXPOSE"}})
	svc.Set("edge_configs", []string{legacy.Id})
	if err := testApp.Save(svc); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, testApp, "erin")
	base := "/api/services/" + svc.Id + "/traffic-configs"
	raw := activityCall(t, testApp, token, "GET", base, "", 200)
	if strings.Contains(string(raw), "DO_NOT_EXPOSE") || strings.Contains(string(raw), "\"config\"") {
		t.Fatal("catalog exposed operator payload")
	}
	var catalog struct {
		Items []struct {
			ID        string `json:"id"`
			Available bool   `json:"available"`
			Selected  bool   `json:"selected"`
		}
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	if len(catalog.Items) != 4 {
		t.Fatalf("catalog=%s", raw)
	}
	for _, item := range catalog.Items {
		if item.ID == legacy.Id && (item.Available || !item.Selected) {
			t.Fatal("legacy must remain removable, unavailable")
		}
	}
	events, _ := testApp.CountRecords("activity_events")
	if events != 0 {
		t.Fatal("catalog read generated activity")
	}
	path := "/api/collections/services/records/" + svc.Id
	body, _ := json.Marshal(map[string]any{"edge_configs": []string{legacy.Id, ip.Id, waf.Id}})
	activityCall(t, testApp, token, "PATCH", path, string(body), 200)
	rows, _ := testApp.FindAllRecords("activity_events")
	if len(rows) != 1 || rows[0].GetString("action") != "service.updated" || !strings.Contains(rows[0].GetString("details"), "edge_configs") {
		t.Fatal("traffic selection missing activity")
	}
	snap, err := renderKproxySnapshot(testApp, edge)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range snap.Routes {
		if r.Identity != nil && r.Identity.ServiceId == svc.Id {
			if r.ResponseStatus != 0 && r.Traffic != nil {
				t.Fatal("internal probe protected")
			}
			if r.ResponseStatus == 0 {
				found = true
				if r.Traffic == nil || !r.Traffic.CrowdsecIp || !r.Traffic.Appsec {
					t.Fatal("missing native policy")
				}
			}
		}
	}
	if !found {
		t.Fatal("no service route")
	}
	if checkTrafficCapabilities(snap, []string{"crowdsec_ip"}) == nil {
		t.Fatal("downgraded edge can bypass AppSec")
	}
	activityCall(t, testApp, token, "PATCH", path, `{"edge_configs":[]}`, 200)
	body, _ = json.Marshal(map[string]any{"edge_configs": []string{legacy.Id}})
	activityCall(t, testApp, token, "PATCH", path, string(body), 400)
	other, _ := newUser(t, testApp, "traffic-stranger")
	otherToken, _ := other.NewAuthToken()
	activityCall(t, testApp, otherToken, "GET", base, "", 404)
}
func TestServiceTrafficRejectsUnavailableAndConflictingProfiles(t *testing.T) {
	app, svc, edge, ip, waf := trafficFixture(t)
	edge.Set("traffic_capabilities", []string{"crowdsec_ip"})
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	svc.Set("edge_configs", []string{waf.Id})
	if _, err := serviceTrafficPolicy(app, svc, true); err == nil {
		t.Fatal("unsupported AppSec selection accepted")
	}
	extra := mustCreate(t, app, "edge_configs", map[string]any{"name": "Strict IP", "kind": "crowdsec_ip", "config": map[string]any{"failure_action": "block"}})
	svc.Set("edge_configs", []string{ip.Id, extra.Id})
	if _, err := serviceTrafficPolicy(app, svc, false); err == nil {
		t.Fatal("conflicting profiles accepted")
	}
	for _, options := range []map[string]any{{"api_key": "SECRET"}, {"body_limit_bytes": 65537}, {"timeout_ms": 0}, {"failure_action": "captcha"}, {"oversize_action": "ignore"}} {
		waf.Set("config", options)
		if _, err := parseTrafficOptions(waf); err == nil {
			t.Fatalf("accepted invalid options: %v", options)
		}
	}
}

func TestAnubisProfileValidationAndComposition(t *testing.T) {
	app, svc, edge, ip, _ := trafficFixture(t)
	profile, err := app.FindFirstRecordByData("edge_configs", "kind", "anubis")
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("edge_configs", []string{profile.Id})
	if _, err := serviceTrafficPolicy(app, svc, true); err == nil {
		t.Fatal("unsupported Anubis selection accepted")
	}
	edge.Set("traffic_capabilities", []string{"crowdsec_ip", "appsec", "anubis"})
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	compiled, err := serviceTrafficPolicy(app, svc, true)
	if err != nil || !compiled.Anubis || compiled.CrowdSec != nil {
		t.Fatal("Anubis incorrectly compiled as CrowdSec", err)
	}
	svc.Set("edge_configs", []string{profile.Id, ip.Id})
	compiled, err = serviceTrafficPolicy(app, svc, true)
	if err != nil || !compiled.Anubis || compiled.CrowdSec == nil || !compiled.CrowdSec.CrowdsecIp || compiled.CrowdSec.Appsec {
		t.Fatal("Anubis profile affected CrowdSec policy", err)
	}
	duplicate := mustCreate(t, app, "edge_configs", map[string]any{"name": "Other Anubis", "kind": "anubis", "config": map[string]any{"mode": "forward_auth"}})
	svc.Set("edge_configs", []string{profile.Id, duplicate.Id})
	if _, err := serviceTrafficPolicy(app, svc, true); err == nil {
		t.Fatal("conflicting Anubis profiles accepted")
	}
	for _, config := range []map[string]any{{"mode": "proxy"}, {"mode": "forward_auth", "failure_action": "allow"}, {"mode": "forward_auth", "api_key": "secret"}} {
		profile.Set("config", config)
		if _, err := parseTrafficOptions(profile); err == nil {
			t.Fatal("unsupported Anubis options accepted")
		}
	}
}
