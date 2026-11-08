package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A pool's architecture is no longer entered by operators: the first runner to join sets it,
// and registration refuses runners whose reported architecture differs from the pool's others.
func init() {
	m.Register(poolArchFromRunnersUp, poolArchFromRunnersDown)
}

func poolArchFromRunnersUp(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	pools.Fields.RemoveByName("arch")
	return app.Save(pools)
}

func poolArchFromRunnersDown(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	pools.Fields.Add(&core.SelectField{Name: "arch", MaxSelect: 1, Values: []string{"amd64", "aarch64"}})
	return app.Save(pools)
}
