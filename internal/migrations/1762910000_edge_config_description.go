package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// description is the text shown with an edge config tile.
func init() {
	m.Register(edgeConfigDescriptionUp, edgeConfigDescriptionDown)
}

func edgeConfigDescriptionUp(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.Add(&core.TextField{Name: "description", Max: 280})
	return app.Save(configs)
}

func edgeConfigDescriptionDown(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.RemoveByName("description")
	return app.Save(configs)
}
