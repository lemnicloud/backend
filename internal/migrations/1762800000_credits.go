package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Credits: a tier's price per cell-hour, and the balance on each namespace.
func init() {
	m.Register(func(app core.App) error {
		tiers, err := app.FindCollectionByNameOrId("tiers")
		if err != nil {
			return err
		}
		tiers.Fields.Add(&core.NumberField{Name: "credits_per_hour", Min: types.Pointer(0.0)})
		if err := app.Save(tiers); err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.Add(
			&core.NumberField{Name: "credits"},
			&core.TextField{Name: "credits_hour", Hidden: true},
		)
		return app.Save(namespaces)
	}, func(app core.App) error {
		tiers, err := app.FindCollectionByNameOrId("tiers")
		if err != nil {
			return err
		}
		tiers.Fields.RemoveByName("credits_per_hour")
		if err := app.Save(tiers); err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.RemoveByName("credits")
		namespaces.Fields.RemoveByName("credits_hour")
		return app.Save(namespaces)
	})
}
