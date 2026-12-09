package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestGitHubMigration(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	for _, name := range []string{"github_connections", "github_deliveries"} {
		if _, err := app.FindCollectionByNameOrId(name); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"git_provider", "git_installation", "git_repo_id", "git_repo", "git_default_branch", "auto_deploy"} {
		if services.Fields.GetByName(name) == nil {
			t.Errorf("services.%s is missing", name)
		}
	}

	deployments, err := app.FindCollectionByNameOrId("deployments")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"github_check_run_id", "github_check_state", "superseded"} {
		if deployments.Fields.GetByName(name) == nil {
			t.Errorf("deployments.%s is missing", name)
		}
	}

	connections, err := app.FindCollectionByNameOrId("github_connections")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"access_token_sealed", "refresh_token_sealed"} {
		field := connections.Fields.GetByName(name)
		if field == nil || !field.GetHidden() {
			t.Errorf("github_connections.%s isn't a hidden sealed column", name)
		}
	}
	if connections.Fields.GetByName("user") != nil {
		t.Error("github_connections still has a member relation")
	}
	if field, ok := connections.Fields.GetByName("account_id").(*core.TextField); !ok || !field.Required {
		t.Error("github_connections.account_id isn't required")
	}
}
