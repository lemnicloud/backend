package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestCloudflareConfigImportsWithoutReplacingOperatorValue(t *testing.T) {
	t.Setenv("CLOUDFLARE_API_TOKEN", "")
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	if err = importCloudflareConfig(app); err != nil {
		t.Fatal(err)
	}
	if count, _ := app.CountRecords("platform_config", dbx.HashExp{"key": "edge.cloudflare_api_token"}); count != 0 {
		t.Fatal("created an empty token setting")
	}
	t.Setenv("CLOUDFLARE_API_TOKEN", "token-canary")
	if err = importCloudflareConfig(app); err != nil {
		t.Fatal(err)
	}
	r, err := app.FindFirstRecordByData("platform_config", "key", "edge.cloudflare_api_token")
	if err != nil || r.GetString("value") != `"token-canary"` || r.GetString("scope") != "global" {
		t.Fatal("token was not imported into global JSON configuration")
	}
	t.Setenv("CLOUDFLARE_API_TOKEN", "different-token")
	if err = importCloudflareConfig(app); err != nil {
		t.Fatal(err)
	}
	r, _ = app.FindRecordById("platform_config", r.Id)
	if r.GetString("value") != `"token-canary"` {
		t.Fatal("existing operator configuration was overwritten")
	}
}
