package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// edge_configs.admin_block merged onto Caddy's admin listener. That is the edge's own setting.
func init() {
	m.Register(dropEdgeConfigAdminBlockUp, dropEdgeConfigAdminBlockDown)
}

func dropEdgeConfigAdminBlockUp(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.RemoveByName("admin_block")
	return app.Save(configs)
}

func dropEdgeConfigAdminBlockDown(app core.App) error {
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		return err
	}
	configs.Fields.Add(&core.JSONField{Name: "admin_block"})
	return app.Save(configs)
}
