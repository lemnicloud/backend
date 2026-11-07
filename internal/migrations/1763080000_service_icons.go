package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
	"github.com/pocketbase/pocketbase/tools/types"
)

// The icon a web service's site declares, fetched by the backend. Kept apart from services so
// that refreshing it never touches a service record or the config revision. Readable by the
// namespace, and written only by the backend.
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
		icons := core.NewBaseCollection("service_icons")
		icons.ListRule = types.Pointer(readerRule)
		icons.ViewRule = types.Pointer(readerRule)
		icons.Fields.Add(
			&core.RelationField{Name: "service", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.FileField{Name: "icon", MaxSelect: 1, MaxSize: 256 << 10, MimeTypes: []string{"image/png", "image/x-icon", "image/vnd.microsoft.icon", "image/svg+xml", "image/gif", "image/jpeg", "image/webp"}},
			// The SHA-256 of icon, so an unchanged icon isn't stored again.
			&core.TextField{Name: "digest", Max: 64, Hidden: true},
			// The release the last successful check saw. A new release is checked again right away.
			&core.TextField{Name: "release", Max: 32, Hidden: true},
			&core.DateField{Name: "checked_at", Hidden: true},
		)
		addTimestamps(icons)
		icons.AddIndex("idx_service_icons_service", true, "service", "")
		return app.Save(icons)
	}, func(app core.App) error {
		icons, err := app.FindCollectionByNameOrId("service_icons")
		if err != nil {
			return err
		}
		return app.Delete(icons)
	})
}
