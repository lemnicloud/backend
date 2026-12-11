package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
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

	if field := services.Fields.GetByName("git_resolved_ref"); field == nil || !field.GetHidden() {
		t.Error("services.git_resolved_ref isn't a hidden column")
	}
	deliveries, err := app.FindCollectionByNameOrId("github_deliveries")
	if err != nil {
		t.Fatal(err)
	}
	if field, ok := deliveries.Fields.GetByName("ref_kind").(*core.SelectField); !ok || len(field.Values) != 2 {
		t.Error("github_deliveries.ref_kind is missing")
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

// The namespace-ownership migration dedupes rows that the old (namespace, user) unique
// index allowed: several members could connect the same account to one namespace.
func TestGitHubConnectionDedupe(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	namespaceCol, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		t.Fatal(err)
	}
	ns := core.NewRecord(namespaceCol)
	ns.Set("slug", "acme")
	ns.Set("kind", "shared")
	if err := app.SaveNoValidate(ns); err != nil {
		t.Fatal(err)
	}

	connections, err := app.FindCollectionByNameOrId("github_connections")
	if err != nil {
		t.Fatal(err)
	}
	connections.RemoveIndex("idx_github_connections_namespace_account")
	if err := app.Save(connections); err != nil {
		t.Fatal(err)
	}

	mk := func(account string, revoked bool) *core.Record {
		row := core.NewRecord(connections)
		row.Set("namespace", ns.Id)
		row.Set("account_id", account)
		row.Set("account_login", "octocat")
		if revoked {
			row.Set("revoked_at", types.NowDateTime())
		}
		if err := app.SaveNoValidate(row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	live := mk("111", false)
	mk("111", true) // same account, revoked: the live row must win
	mk("", false)   // no account ID: unusable, must be deleted

	if err := dedupeGitHubConnections(app); err != nil {
		t.Fatal(err)
	}
	keep, err := app.FindAllRecords("github_connections")
	if err != nil {
		t.Fatal(err)
	}
	if len(keep) != 1 || keep[0].Id != live.Id {
		t.Fatalf("kept %d rows, want only the live one", len(keep))
	}
}
