package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A link to a runtime's own documentation of its environment variables, shown beside them.
func init() {
	m.Register(func(app core.App) error {
		runtimes, err := app.FindCollectionByNameOrId("runtimes")
		if err != nil {
			return err
		}
		runtimes.Fields.Add(&core.URLField{Name: "env_reference", OnlyDomains: nil})
		return app.Save(runtimes)
	}, func(app core.App) error {
		runtimes, err := app.FindCollectionByNameOrId("runtimes")
		if err != nil {
			return err
		}
		runtimes.Fields.RemoveByName("env_reference")
		return app.Save(runtimes)
	})
}
