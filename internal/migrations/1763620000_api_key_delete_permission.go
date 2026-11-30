package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		keys.Fields.GetByName("permission").(*core.SelectField).Values = []string{"read", "deploy", "write", "delete"}
		return app.Save(keys)
	}, func(app core.App) error {
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		// Revocation prevents a downgrade and later upgrade from reactivating these keys.
		if _, err := app.DB().Delete("api_keys", dbx.HashExp{"permission": "delete"}).Execute(); err != nil {
			return err
		}
		keys.Fields.GetByName("permission").(*core.SelectField).Values = []string{"read", "deploy", "write"}
		return app.Save(keys)
	})
}
