package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A service can have several webhooks, for example one per repository host or mirror, each with
// an optional name to tell them apart.
func init() {
	m.Register(multipleWebhooks, nil)
}

func multipleWebhooks(app core.App) error {
	webhooks, err := app.FindCollectionByNameOrId("webhooks")
	if err != nil {
		return err
	}
	webhooks.RemoveIndex("idx_webhooks_service")
	webhooks.AddIndex("idx_webhooks_service", false, "service", "")
	webhooks.Fields.Add(&core.TextField{Name: "name", Max: 64})
	return app.Save(webhooks)
}
