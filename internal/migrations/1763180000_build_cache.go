package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A family's build cache is cleared by incrementing the parent's generation.
// Writers cannot set the field. The clear endpoint does.
func init() {
	m.Register(buildCacheUp, buildCacheDown)
}

func buildCacheUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.NumberField{Name: "build_cache_generation", OnlyInt: true, Min: types.Pointer(0.0)})
	return app.Save(services)
}

func buildCacheDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("build_cache_generation")
	return app.Save(services)
}
