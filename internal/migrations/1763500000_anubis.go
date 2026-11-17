package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.BoolField{Name: "anubis_enabled"})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("anubis_enabled")
		return app.Save(c)
	})
}
