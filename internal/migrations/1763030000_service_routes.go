package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A route sends a path on a service's addresses to another service in its namespace. Readable by the namespace, and written only through the backend's own routes.
func init() {
	m.Register(func(app core.App) error {
		services, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		routes := core.NewBaseCollection("service_routes")
		routes.ListRule = types.Pointer(readerRule)
		routes.ViewRule = types.Pointer(readerRule)
		routes.Fields.Add(
			&core.RelationField{Name: "service", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
			&core.TextField{Name: "path", Required: true, Max: 128, Pattern: `^(/[A-Za-z0-9._~-]+)+$`},
			&core.RelationField{Name: "target", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.BoolField{Name: "strip_path"},
		)
		addTimestamps(routes)
		routes.AddIndex("idx_service_routes_service_path", true, "service, path", "")
		return app.Save(routes)
	}, func(app core.App) error {
		routes, err := app.FindCollectionByNameOrId("service_routes")
		if err != nil {
			return err
		}
		return app.Delete(routes)
	})
}
