package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// GitHub services and their App credentials. A service that builds from a GitHub App
// installation gets its repository URL from the backend instead of a Git secret. Connections
// hold the OAuth tokens per namespace; the later migration makes them namespace-owned.
// Deliveries are the App webhook's replay protection. Neither collection has API rules:
// everything goes through the GitHub routes. See docs/github.md.
func init() {
	m.Register(githubUp, githubDown)
}

func githubUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	deployments, err := app.FindCollectionByNameOrId("deployments")
	if err != nil {
		return err
	}

	services.Fields.Add(
		&core.SelectField{Name: "git_provider", MaxSelect: 1, Values: []string{"git", "github"}},
		&core.TextField{Name: "git_installation", Max: 32},
		&core.TextField{Name: "git_repo_id", Max: 32},
		&core.TextField{Name: "git_repo", Max: 255},
		&core.TextField{Name: "git_default_branch", Max: 255},
		&core.BoolField{Name: "auto_deploy"},
	)
	services.AddIndex("idx_services_git_repo", false, "git_provider, git_repo_id", "")
	if err := app.Save(services); err != nil {
		return err
	}
	// Existing services are Git services. New GitHub services set this explicitly.
	if _, err := app.DB().NewQuery("UPDATE services SET git_provider = 'git' WHERE git_provider = ''").Execute(); err != nil {
		return err
	}

	connections := core.NewBaseCollection("github_connections")
	connections.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "user", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "account_id", Max: 32},
		&core.TextField{Name: "account_login", Max: 64},
		&core.SelectField{Name: "account_type", MaxSelect: 1, Values: []string{"User", "Organization"}},
		&core.TextField{Name: "avatar_url", Max: 512},
		// Kept as access_token/refresh_token in memory; the sealed-field hooks write these.
		&core.TextField{Name: "access_token_sealed", Hidden: true, Max: 16384},
		&core.TextField{Name: "refresh_token_sealed", Hidden: true, Max: 16384},
		&core.DateField{Name: "expires_at"},
		&core.DateField{Name: "refresh_expires_at"},
		&core.DateField{Name: "revoked_at"},
	)
	addTimestamps(connections)
	connections.AddIndex("idx_github_connections_namespace_user", true, "namespace, user", "")
	if err := app.Save(connections); err != nil {
		return err
	}

	deliveries := core.NewBaseCollection("github_deliveries")
	deliveries.Fields.Add(
		&core.TextField{Name: "delivery_id", Required: true, Max: 128},
		&core.SelectField{Name: "event", Required: true, MaxSelect: 1, Values: []string{"push", "check_run"}},
		&core.TextField{Name: "installation", Max: 32},
		&core.TextField{Name: "repo_id", Max: 32},
		&core.TextField{Name: "branch", Max: 255},
		&core.TextField{Name: "commit", Max: 64},
		&core.RelationField{Name: "service", CollectionId: services.Id, MaxSelect: 1, CascadeDelete: true},
		&core.SelectField{Name: "outcome", Required: true, MaxSelect: 1, Values: []string{"pending", "deployed", "ignored", "rejected"}},
		&core.TextField{Name: "message", Max: 1024},
		&core.RelationField{Name: "deployment", CollectionId: deployments.Id, MaxSelect: 1},
	)
	addTimestamps(deliveries)
	deliveries.AddIndex("idx_github_deliveries_delivery_service", true, "delivery_id, service", "")
	deliveries.AddIndex("idx_github_deliveries_service_created", false, "service, created", "")
	if err := app.Save(deliveries); err != nil {
		return err
	}

	deployments.Fields.Add(
		&core.TextField{Name: "github_check_run_id", Hidden: true, Max: 32},
		&core.TextField{Name: "github_check_state", Hidden: true, Max: 32},
		&core.BoolField{Name: "superseded"},
	)
	return app.Save(deployments)
}

func githubDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.RemoveIndex("idx_services_git_repo")
	for _, field := range []string{"git_provider", "git_installation", "git_repo_id", "git_repo", "git_default_branch", "auto_deploy"} {
		services.Fields.RemoveByName(field)
	}
	if err := app.Save(services); err != nil {
		return err
	}

	deployments, err := app.FindCollectionByNameOrId("deployments")
	if err != nil {
		return err
	}
	for _, field := range []string{"github_check_run_id", "github_check_state", "superseded"} {
		deployments.Fields.RemoveByName(field)
	}
	if err := app.Save(deployments); err != nil {
		return err
	}

	for _, name := range []string{"github_deliveries", "github_connections"} {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			continue
		}
		if err := app.Delete(collection); err != nil {
			return err
		}
	}
	return nil
}
