package migrations

import (
	"crypto/rand"
	"math/big"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Each namespace is charged at one fixed UTC minute, on a five-minute mark, so the
// hourly bill is spread across the hour instead of landing on everyone at once.
func init() {
	m.Register(func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.Add(&core.NumberField{
			Name: "credits_minute", OnlyInt: true, Min: types.Pointer(0.0), Max: types.Pointer(55.0), Hidden: true,
		})
		if err := app.Save(namespaces); err != nil {
			return err
		}
		records, err := app.FindAllRecords("namespaces")
		if err != nil {
			return err
		}
		for _, r := range records {
			n, err := rand.Int(rand.Reader, big.NewInt(12))
			if err != nil {
				return err
			}
			_, err = app.DB().NewQuery(`UPDATE namespaces SET credits_minute = {:n} WHERE id = {:id}`).
				Bind(dbx.Params{"n": int(n.Int64()) * 5, "id": r.Id}).Execute()
			if err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.RemoveByName("credits_minute")
		return app.Save(namespaces)
	})
}
