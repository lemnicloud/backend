package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		// At most one per service; the endpoint clears the others.
		c.Fields.Add(&core.BoolField{Name: "redirect_default"})
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("redirect_default")
		return app.Save(c)
	})
}
