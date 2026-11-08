package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Uploaded certificates are no longer classified by trust.
func init() {
	m.Register(func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		c.Fields.RemoveByName("certificate_trust")
		return app.Save(c)
	}, func(app core.App) error {
		c, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.SelectField{Name: "certificate_trust", MaxSelect: 1, Values: []string{"public", "private"}})
		return app.Save(c)
	})
}
