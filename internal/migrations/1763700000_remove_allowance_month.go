package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.RemoveByName("allowance_month")
		return app.Save(namespaces)
	}, func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.Add(&core.TextField{Name: "allowance_month", Hidden: true})
		return app.Save(namespaces)
	})
}
