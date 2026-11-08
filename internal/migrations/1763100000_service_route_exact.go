package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// An exact route answers its path alone: not the paths under it, and no redirect to its path
// with a slash. A path can have one route of each kind, so /api can go to one service and
// /api/... to another.
func init() {
	m.Register(func(app core.App) error {
		routes, err := app.FindCollectionByNameOrId("service_routes")
		if err != nil {
			return err
		}
		routes.Fields.Add(&core.BoolField{Name: "exact"})
		routes.RemoveIndex("idx_service_routes_service_path")
		routes.AddIndex("idx_service_routes_service_path", true, "service, path, exact", "")
		return app.Save(routes)
	}, func(app core.App) error {
		routes, err := app.FindCollectionByNameOrId("service_routes")
		if err != nil {
			return err
		}
		if _, err := app.DB().NewQuery(`DELETE FROM service_routes WHERE exact = TRUE`).Execute(); err != nil {
			return err
		}
		routes.Fields.RemoveByName("exact")
		routes.RemoveIndex("idx_service_routes_service_path")
		routes.AddIndex("idx_service_routes_service_path", true, "service, path", "")
		return app.Save(routes)
	})
}
