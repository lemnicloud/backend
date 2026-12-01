package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// charge_credits is an operator switch, set by superusers at /_/. Hide it from members' API
// responses; superusers still see and set it.
func init() {
	hide := func(hidden bool) func(core.App) error {
		return func(app core.App) error {
			namespaces, err := app.FindCollectionByNameOrId("namespaces")
			if err != nil {
				return err
			}
			field, ok := namespaces.Fields.GetByName("charge_credits").(*core.BoolField)
			if !ok {
				return nil
			}
			field.Hidden = hidden
			return app.Save(namespaces)
		}
	}
	m.Register(hide(true), hide(false))
}
