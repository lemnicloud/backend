package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// icon is a Lucide icon name (for example "shield-check") shown on the edge config's HTTP card.
func init() {
	m.Register(edgeConfigIconUp, edgeConfigIconDown)
}

func edgeConfigIconUp(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.Add(&core.TextField{Name: "icon", Max: 64, Pattern: `^[a-z0-9-]*$`})
	return app.Save(configs)
}

func edgeConfigIconDown(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.RemoveByName("icon")
	return app.Save(configs)
}
