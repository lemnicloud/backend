package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Gift cards. Redeeming one adds credit to the user's personal namespace.
func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		users.Fields.Add(&core.TextField{Name: "pending_code", Max: 32})
		if err := app.Save(users); err != nil {
			return err
		}

		codes := core.NewBaseCollection("credit_codes")
		codes.Fields.Add(
			&core.TextField{Name: "code", Required: true, Max: 32},
			&core.NumberField{Name: "credits", Required: true, Min: types.Pointer(1.0)},
			&core.NumberField{Name: "max_uses", OnlyInt: true, Min: types.Pointer(0.0)},
			&core.NumberField{Name: "uses", OnlyInt: true, Min: types.Pointer(0.0), Hidden: true},
			&core.BoolField{Name: "active"},
			&core.TextField{Name: "note", Max: 280},
		)
		addTimestamps(codes)
		codes.AddIndex("idx_credit_codes_code", true, "code", "")
		if err := app.Save(codes); err != nil {
			return err
		}

		redemptions := core.NewBaseCollection("credit_redemptions")
		redemptions.Fields.Add(
			&core.RelationField{Name: "user", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.TextField{Name: "code", Required: true, Max: 32},
			&core.NumberField{Name: "credits", Min: types.Pointer(0.0)},
		)
		addTimestamps(redemptions)
		redemptions.AddIndex("idx_credit_redemptions_user_code", true, "user, code", "")
		return app.Save(redemptions)
	}, func(app core.App) error {
		for _, name := range []string{"credit_redemptions", "credit_codes"} {
			col, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				continue
			}
			if err := app.Delete(col); err != nil {
				return err
			}
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		users.Fields.RemoveByName("pending_code")
		return app.Save(users)
	})
}
