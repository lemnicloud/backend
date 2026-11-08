package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// charge_credits is an operator switch. Setting it charges that namespace now,
// and the save stores it as false again.
func init() {
	m.Register(func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.Add(&core.BoolField{Name: "charge_credits"})
		return app.Save(namespaces)
	}, func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.RemoveByName("charge_credits")
		return app.Save(namespaces)
	})
}
