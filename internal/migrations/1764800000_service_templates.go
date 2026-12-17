package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Service templates: each definition creates several connected services. The runtimes
// repository's templates/ directory is the source and writes the definitions; operators switch
// them on and order them here. Users read the enabled ones through
// /api/platform/service-templates, so the collection has no user rules.
func init() {
	m.Register(func(app core.App) error {
		templates := core.NewBaseCollection("service_templates")
		templates.Fields.Add(
			&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
			&core.JSONField{Name: "definition", Required: true, MaxSize: 65536},
			&core.BoolField{Name: "enabled"},
			&core.NumberField{Name: "sort_order", OnlyInt: true},
		)
		addTimestamps(templates)
		templates.AddIndex("idx_service_templates_name", true, "name", "")
		return app.Save(templates)
	}, func(app core.App) error {
		templates, err := app.FindCollectionByNameOrId("service_templates")
		if err != nil {
			return err
		}
		return app.Delete(templates)
	})
}
