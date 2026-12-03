package platform

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"testing"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func TestServiceOptionsEligibilityConfigurationAndActivity(t *testing.T) {
	app, _ := newRPCApp(t)
	source, _, _ := deployFixture(t, app, 1)
	source, _ = app.FindRecordById("services", source.Id)
	network := mustCreate(t, app, "networks", map[string]any{"namespace": source.GetString("namespace"), "name": "default", "ip_range": "10.188.0.0/24"})
	source.Set("network", network.Id)
	if err := app.Save(source); err != nil {
		t.Fatal(err)
	}
	rt := mustCreate(t, app, "runtimes", map[string]any{"name": "mariadb", "application": true, "private": true, "entrypoint": "true", "default_port": 3306, "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{mustPool(t, app, source)}, "enabled": true})
	target := mustCreate(t, app, "services", map[string]any{"namespace": source.GetString("namespace"), "network": network.Id, "name": "database", "repo_url": "https://git.example.com/database.git", "type": "private", "port": 3306, "runtime": rt.Id, "entrypoint": "true", "tier": source.GetString("tier"), "cell_count": 1, "desired_state": "stopped"})
	endpoint := "database." + network.GetString("name") + ".internal:3306"
	if !serviceEndpointEligible(app, source, "mariadb", endpoint) || serviceEndpointEligible(app, source, "postgresql", endpoint) || serviceEndpointEligible(app, source, "mariadb", "database.other.internal:3306") || serviceEndpointEligible(app, source, "mariadb", "database."+network.GetString("name")+".internal:3307") {
		t.Fatal("eligibility mismatch")
	}
	fields := map[string]*api.RPCField{"database": {Type: "service", Runtime: "mariadb", Required: true}}
	if validateRPCServices(app, source, fields, map[string]any{"database": endpoint}) != nil {
		t.Fatal("valid RPC endpoint rejected")
	}
	optional := map[string]*api.RPCField{"database": {Type: "service", Runtime: "mariadb"}}
	if validateRPCServices(app, source, optional, map[string]any{}) != nil {
		t.Fatal("optional empty service field rejected")
	}
	if validateRPCServices(app, source, fields, map[string]any{}) == nil {
		t.Fatal("missing required service field accepted")
	}
	if validateRPCServices(app, source, fields, map[string]any{"database": "not-an-endpoint"}) == nil {
		t.Fatal("invalid endpoint accepted")
	}
	if validateRPCServices(app, source, fields, map[string]any{"database": endpoint}) != nil {
		t.Fatal("valid RPC endpoint rejected on retry")
	}
	if validateRPCServices(app, source, map[string]*api.RPCField{"database": {Type: "service", Runtime: "postgresql", Required: true}}, map[string]any{"database": endpoint}) == nil {
		t.Fatal("wrong-runtime endpoint accepted")
	}
	target, _ = app.FindRecordById("services", target.Id)
	target.Set("port", 3307)
	if err := app.Save(target); err != nil {
		t.Fatal(err)
	}
	if validateRPCServices(app, source, fields, map[string]any{"database": endpoint}) == nil {
		t.Fatal("stale listener endpoint accepted")
	}
	target.Set("port", 3306)
	if err := app.Save(target); err != nil {
		t.Fatal(err)
	}
	if validateRPCServices(app, source, fields, map[string]any{"database": endpoint}) != nil {
		t.Fatal("restored listener endpoint rejected")
	}
	otherNS := source.Clone()
	otherNS.Set("namespace", "not-the-namespace")
	if validateRPCServices(app, otherNS, fields, map[string]any{"database": endpoint}) == nil {
		t.Fatal("cross-namespace endpoint accepted")
	}
	required := map[string]RequiredEnv{"DB_HOST": {Type: "service", Runtime: "mariadb"}}
	for _, secret := range []bool{false, true} {
		got := unmetRequiredForService(app, source, required, func(string) (string, bool, bool) { return endpoint, secret, true })
		if (got == "") == secret {
			t.Fatal("secret configuration validation mismatch")
		}
	}
	// Required configuration is checked through the same save/deploy paths as manual API inputs.
	sourceRuntime, _ := app.FindRecordById("runtimes", source.GetString("runtime"))
	sourceRuntime.Set("required_envs", required)
	if err := app.Save(sourceRuntime); err != nil {
		t.Fatal(err)
	}
	if msg := unmetRequiredInputs(app, source, []envVarInput{{Key: "DB_HOST", Value: ptr(endpoint)}}); msg != "" {
		t.Fatal(msg)
	}
	if msg := unmetRequiredInputs(app, source, []envVarInput{{Key: "DB_HOST", Value: ptr("db.example.com:3306")}}); msg != "" {
		t.Fatal("custom configuration endpoint rejected")
	}
	if msg := unmetRequiredInputs(app, source, []envVarInput{{Key: "DB_HOST", Value: ptr(endpoint), Stage: envStageBuild}}); msg == "" {
		t.Fatal("build-stage dependency accepted")
	}
	for _, spec := range []RequiredEnv{{Type: "service", Runtime: "mariadb", Secret: true}, {Type: "service", Default: endpoint}, {Runtime: "mariadb"}, {Type: "service", Runtime: "../mariadb"}} {
		current, _ := app.FindRecordById("runtimes", sourceRuntime.Id)
		current.Set("required_envs", map[string]RequiredEnv{"DB_HOST": spec})
		if app.Save(current) == nil {
			t.Fatal("invalid configuration selector metadata accepted")
		}
	}
	// A foreign namespace cannot borrow a network or endpoint from this one.
	foreign := source.Clone()
	foreign.Set("namespace", "not-the-namespace")
	if serviceEndpointEligible(app, foreign, "mariadb", endpoint) {
		t.Fatal("cross-namespace endpoint accepted")
	}
	other := mustCreate(t, app, "networks", map[string]any{"namespace": source.GetString("namespace"), "name": "other", "ip_range": "10.199.0.0/24"})
	changed := source.Clone()
	changed.Set("network", other.Id)
	if serviceEndpointEligible(app, changed, "mariadb", endpoint) {
		t.Fatal("cross-network endpoint accepted")
	}
	server := serveApp(t, app)
	count := func() int64 {
		n, err := app.CountRecords("activity_events", nil)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := count()
	path := server.URL + "/api/namespaces/" + source.GetString("namespace") + "/service-options?network=" + network.Id + "&runtime=mariadb&selected=" + url.QueryEscape(endpoint)
	req, _ := http.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", userToken(t, app, "erin"))
	response, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 {
		t.Fatalf("choices: %d %s", response.StatusCode, body)
	}
	var result struct {
		Items    []serviceOption `json:"items"`
		Selected *serviceOption  `json:"selected"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if len(result.Items) != 1 || result.Items[0].ID != target.Id || result.Selected == nil || result.Selected.Endpoint != endpoint {
		t.Fatalf("choices mismatch %s", body)
	}
	req, _ = http.NewRequest("GET", path+"&search=no-match-at-all", nil)
	req.Header.Set("Authorization", userToken(t, app, "erin"))
	response, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(response.Body)
	response.Body.Close()
	result.Items = nil
	result.Selected = nil
	if err := json.Unmarshal(body, &result); err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != 200 || len(result.Items) != 0 || result.Selected == nil {
		t.Fatal("selected service was lost outside search results")
	}
	if count() != before {
		t.Fatal("read created activity")
	}
	_, _ = newUser(t, app, "selector-stranger")
	req, _ = http.NewRequest("GET", path, nil)
	req.Header.Set("Authorization", userToken(t, app, "selector-stranger"))
	response, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != 404 {
		t.Fatal("foreign namespace choices exposed")
	}
}

func mustPool(t *testing.T, app core.App, svc *core.Record) string {
	t.Helper()
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	group, err := app.FindRecordById("tier_groups", tier.GetString("group"))
	if err != nil {
		t.Fatal(err)
	}
	return group.GetString("pool")
}
