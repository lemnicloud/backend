package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A runtime can require a minimum tier: min_cpu (CPUs, as on a tier) and
// min_memory_mb. Zero means no minimum. Not part of the template.
func init() {
	m.Register(runtimeMinimumsUp, runtimeMinimumsDown)
}

func runtimeMinimumsUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.NumberField{Name: "min_cpu", Min: types.Pointer(0.0)},
		&core.NumberField{Name: "min_memory_mb", OnlyInt: true, Min: types.Pointer(0.0)},
	)
	return app.Save(runtimes)
}

func runtimeMinimumsDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("min_cpu")
	runtimes.Fields.RemoveByName("min_memory_mb")
	return app.Save(runtimes)
}
