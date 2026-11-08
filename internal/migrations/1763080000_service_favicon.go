package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The icon a web service's own site declares, fetched on demand by GET /api/services/{id}/favicon
// and refetched when favicon_fetched_at is more than a day old. Both are hidden: the endpoint is
// the only way to read them, and the backend writes them without touching the record's other fields.
func init() {
	m.Register(func(app core.App) error {
		services, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		services.Fields.Add(
			&core.FileField{Name: "favicon", Hidden: true, MaxSelect: 1, MaxSize: 256 << 10, MimeTypes: []string{"image/png", "image/x-icon", "image/vnd.microsoft.icon", "image/svg+xml", "image/gif", "image/jpeg", "image/webp"}},
			&core.DateField{Name: "favicon_fetched_at", Hidden: true},
		)
		return app.Save(services)
	}, func(app core.App) error {
		services, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		services.Fields.RemoveByName("favicon")
		services.Fields.RemoveByName("favicon_fetched_at")
		return app.Save(services)
	})
}
