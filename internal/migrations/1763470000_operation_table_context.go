package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		c, e := app.FindCollectionByNameOrId("service_operation_runs")
		if e != nil {
			return e
		}
		c.Fields.Add(&core.TextField{Name: "context_hash", Max: 64, Hidden: true})
		return app.Save(c)
	}, func(app core.App) error {
		c, e := app.FindCollectionByNameOrId("service_operation_runs")
		if e != nil {
			return e
		}
		c.Fields.RemoveByName("context_hash")
		return app.Save(c)
	})
}
