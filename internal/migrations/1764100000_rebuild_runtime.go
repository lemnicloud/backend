package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// rebuild is an operator switch. Setting it to true queues a fresh runtime version
// even when the definition hash already has a ready version, then the save stores
// false again. Hidden from the API like the other operator controls.
func init() {
	m.Register(func(app core.App) error {
		runtimes, err := app.FindCollectionByNameOrId("runtimes")
		if err != nil {
			return err
		}
		runtimes.Fields.Add(&core.BoolField{Name: "rebuild", Hidden: true})
		return app.Save(runtimes)
	}, func(app core.App) error {
		runtimes, err := app.FindCollectionByNameOrId("runtimes")
		if err != nil {
			return err
		}
		runtimes.Fields.RemoveByName("rebuild")
		return app.Save(runtimes)
	})
}
