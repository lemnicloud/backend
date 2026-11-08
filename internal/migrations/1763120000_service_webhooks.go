package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A service can have one webhook that redeploys it on a push. Its secret is sealed with the
// namespace's key: the signed kinds need it back to compute an HMAC. Deliveries are kept for
// replay protection and so the console can say why a push didn't deploy. Neither collection has
// API rules: everything goes through /api/webhooks/{id} and /api/services/{id}/webhook.
// A release pinned to a pushed commit is checked out at exactly that commit, or fails.
func init() {
	m.Register(serviceWebhooks, nil)
}

func serviceWebhooks(app core.App) error {
	find := func(name string) (*core.Collection, error) { return app.FindCollectionByNameOrId(name) }
	services, err := find("services")
	if err != nil {
		return err
	}
	namespaces, err := find("namespaces")
	if err != nil {
		return err
	}
	users, err := find("users")
	if err != nil {
		return err
	}
	deployments, err := find("deployments")
	if err != nil {
		return err
	}
	releases, err := find("releases")
	if err != nil {
		return err
	}

	webhooks := core.NewBaseCollection("webhooks")
	webhooks.Fields.Add(
		&core.RelationField{Name: "service", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"github", "gitlab", "gitea", "generic"}},
		&core.TextField{Name: "secret_sealed", Hidden: true, Max: 1024},
		&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
		&core.DateField{Name: "last_delivery_at"},
		&core.TextField{Name: "last_delivery_id", Max: 128},
	)
	addTimestamps(webhooks)
	webhooks.AddIndex("idx_webhooks_service", true, "service", "")
	if err := app.Save(webhooks); err != nil {
		return err
	}

	deliveries := core.NewBaseCollection("webhook_deliveries")
	deliveries.Fields.Add(
		&core.RelationField{Name: "webhook", CollectionId: webhooks.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "delivery_id", Max: 128},
		&core.TextField{Name: "event", Max: 64},
		&core.TextField{Name: "branch", Max: 255},
		&core.TextField{Name: "commit", Max: 64},
		&core.SelectField{Name: "outcome", Required: true, MaxSelect: 1, Values: []string{"deployed", "ignored", "rejected"}},
		&core.TextField{Name: "message", Max: 1024},
		&core.RelationField{Name: "deployment", CollectionId: deployments.Id, MaxSelect: 1},
	)
	addTimestamps(deliveries)
	deliveries.AddIndex("idx_webhook_deliveries_id", true, "webhook, delivery_id", "delivery_id != ''")
	deliveries.AddIndex("idx_webhook_deliveries_created", false, "webhook, created", "")
	if err := app.Save(deliveries); err != nil {
		return err
	}

	releases.Fields.Add(&core.BoolField{Name: "pinned"})
	if err := app.Save(releases); err != nil {
		return err
	}
	deployments.Fields.Add(&core.RelationField{Name: "webhook", CollectionId: webhooks.Id, MaxSelect: 1})
	return app.Save(deployments)
}
