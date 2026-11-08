package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Users pick a runner pool as a "model" before picking a tier. Pools get an operator-set
// display name and description for that, so users never see architectures or host details.
func init() {
	m.Register(poolModelsUp, poolModelsDown)
}

func poolModelsUp(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	pools.Fields.Add(
		&core.TextField{Name: "display_name", Max: 64},
		&core.TextField{Name: "description", Max: 280},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
	)
	return app.Save(pools)
}

func poolModelsDown(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	for _, f := range []string{"display_name", "description", "sort_order"} {
		pools.Fields.RemoveByName(f)
	}
	return app.Save(pools)
}
