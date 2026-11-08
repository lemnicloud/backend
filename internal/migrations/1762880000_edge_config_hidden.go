package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Hidden edge configs hold default proxy JSON and are not shown as tiles.
func init() {
	m.Register(edgeConfigHiddenUp, edgeConfigHiddenDown)
}

func edgeConfigHiddenUp(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.Add(&core.BoolField{Name: "hidden"})
	return app.Save(configs)
}

func edgeConfigHiddenDown(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.RemoveByName("hidden")
	return app.Save(configs)
}
