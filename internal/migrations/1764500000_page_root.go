package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Page root: the folder in the volume a page serves, such as "static" or "build/site".
// Empty serves the volume's top level. The platform package normalizes and validates it.
func init() {
	m.Register(func(app core.App) error {
		pages, err := app.FindCollectionByNameOrId("pages")
		if err != nil {
			return err
		}
		pages.Fields.Add(&core.TextField{Name: "root", Max: 200})
		return app.Save(pages)
	}, func(app core.App) error {
		pages, err := app.FindCollectionByNameOrId("pages")
		if err != nil {
			return err
		}
		pages.Fields.RemoveByName("root")
		return app.Save(pages)
	})
}
