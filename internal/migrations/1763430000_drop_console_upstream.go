package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		edges, err := app.FindCollectionByNameOrId("edges")
		if err != nil {
			return err
		}
		edges.Fields.RemoveByName("console_upstream")
		return app.Save(edges)
	}, nil)
}
