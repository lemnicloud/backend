package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(stayCurrentUp, stayCurrentDown) }

func stayCurrentUp(app core.App) error {
	c, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	c.Fields.Add(&core.BoolField{Name: "stay_current"}, &core.TextField{Name: "runtime_update_attempt", Hidden: true})
	if err := app.Save(c); err != nil {
		return err
	}
	// Existing services start with the same default as newly created services.
	_, err = app.DB().NewQuery("UPDATE services SET stay_current = TRUE").Execute()
	return err
}

func stayCurrentDown(app core.App) error {
	c, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	c.Fields.RemoveByName("stay_current")
	c.Fields.RemoveByName("runtime_update_attempt")
	return app.Save(c)
}
