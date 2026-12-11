package platform

import (
	"encoding/json"
	"testing"
)

// An environment change rolls the cells without GitHub: its release reuses the checkout and
// is never sent to a runner as a checkout, so no clone token is needed.
func TestGitHubEnvChangeRollsOutWithoutGitHub(t *testing.T) {
	f := newScheduleFixture(t)
	// No GitHub App is configured, so minting any token fails.
	svc, err := f.app.FindFirstRecordByData("services", "name", "hello")
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("git_provider", "github")
	svc.Set("git_installation", "7001")
	svc.Set("git_repo_id", "7002")
	svc.Set("git_repo", "acme-org/env")
	svc.Set("git_default_branch", "main")
	svc.Set("repo_url", "https://github.com/acme-org/env.git")
	svc.Set("ref", "")
	if err := f.app.SaveNoValidate(svc); err != nil {
		t.Fatal(err)
	}
	rel, err := f.app.FindFirstRecordByData("releases", "service", svc.Id)
	if err != nil {
		t.Fatal(err)
	}
	if err := setRelease(f.app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, f.app, "erin")
	raw := activityCall(t, f.app, token, "PUT", "/api/services/"+svc.Id+"/env", `{"vars":[{"key":"GREETING","value":"hello"}]}`, 200)
	var out struct {
		Changed    bool           `json:"changed"`
		Deployment map[string]any `json:"deployment"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if !out.Changed || out.Deployment == nil {
		t.Fatalf("env change response = %s", raw)
	}
	svc, _ = f.app.FindRecordById("services", svc.Id)
	current, err := f.app.FindRecordById("releases", svc.GetString("release"))
	if err != nil || current.Id == rel.Id || current.GetString("reason") != "env" {
		t.Fatalf("current release = %v, %v", current, err)
	}
}
