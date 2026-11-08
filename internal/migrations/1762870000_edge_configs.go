package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Extra Caddy handlers an operator can attach to a web service.
// default_enabled is only the starting choice. A new service takes every
// config that has it on, and a new config with it on is attached to the
// services that already exist. Changing it later leaves those links as they are.
func init() {
	m.Register(edgeConfigsUp, edgeConfigsDown)
}

func edgeConfigsUp(app core.App) error {
	configs := core.NewBaseCollection("edge_configs")
	configs.ListRule = types.Pointer(usersOnly)
	configs.ViewRule = types.Pointer(usersOnly)
	configs.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 100},
		&core.BoolField{Name: "default_enabled"},
		&core.JSONField{Name: "config", Required: true},
		&core.JSONField{Name: "admin_block"},
	)
	addTimestamps(configs)
	configs.AddIndex("idx_edge_configs_name", true, "name", "")
	if err := app.Save(configs); err != nil {
		return err
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.RelationField{
		Name:         "edge_configs",
		CollectionId: configs.Id,
		MaxSelect:    9999,
	})
	return app.Save(services)
}

func edgeConfigsDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("edge_configs")
	if err := app.Save(services); err != nil {
		return err
	}
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	return app.Delete(configs)
}
