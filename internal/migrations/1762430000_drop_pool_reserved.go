package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Runners are dedicated machines: a runner's capacity is its CPUs and memory times the pool's
// overcommit ratios, with nothing held back per pool.
func init() {
	m.Register(dropPoolReservedUp, dropPoolReservedDown)
}

func dropPoolReservedUp(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	pools.Fields.RemoveByName("reserved_cpu")
	pools.Fields.RemoveByName("reserved_memory")
	return app.Save(pools)
}

func dropPoolReservedDown(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	pools.Fields.Add(
		&core.NumberField{Name: "reserved_cpu", Min: types.Pointer(0.0)},
		&core.NumberField{Name: "reserved_memory", OnlyInt: true, Min: types.Pointer(0.0), Help: "bytes"},
	)
	return app.Save(pools)
}
