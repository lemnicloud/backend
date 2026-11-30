package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		keys := core.NewBaseCollection("api_keys")
		keys.Fields.Add(
			&core.RelationField{Name: "owner", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.SelectField{Name: "permission", Required: true, MaxSelect: 1, Values: []string{"read", "deploy"}},
			&core.TextField{Name: "name", Required: true, Max: 64},
			&core.TextField{Name: "token_hash", Required: true, Hidden: true, Min: 64, Max: 64},
		)
		keys.Fields.Add(&core.AutodateField{Name: "created", OnCreate: true})
		keys.AddIndex("idx_api_keys_owner", false, "owner, created", "")
		return app.Save(keys)
	}, func(app core.App) error {
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		return app.Delete(keys)
	})
}
