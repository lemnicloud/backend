package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Memory can be oversold like CPU: memory_overcommit loses its 1.0 ceiling. Each cell keeps
// its hard cap; past 1.0 the caps together can exceed a runner's RAM, and the host may page
// cell memory out to swap under pressure.
func init() {
	m.Register(allowMemoryOversellUp, allowMemoryOversellDown)
}

func allowMemoryOversellUp(app core.App) error {
	return setMemoryOvercommitMax(app, nil)
}

func allowMemoryOversellDown(app core.App) error {
	return setMemoryOvercommitMax(app, types.Pointer(1.0))
}

func setMemoryOvercommitMax(app core.App, max *float64) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	if f, ok := pools.Fields.GetByName("memory_overcommit").(*core.NumberField); ok {
		f.Max = max
	}
	return app.Save(pools)
}
