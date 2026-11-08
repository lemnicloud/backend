package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Users pick a runtime when they create a service, from a grid of cards: runtimes get an
// operator-set display name, description, icon and order. None of these change the template,
// so editing them never triggers a build.
func init() {
	m.Register(runtimePresentationUp, runtimePresentationDown)
}

var runtimePresentationFields = []string{"display_name", "description", "icon", "sort_order"}

func runtimePresentationUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.TextField{Name: "display_name", Max: 64},
		&core.TextField{Name: "description", Max: 280},
		&core.FileField{Name: "icon", MaxSelect: 1, MaxSize: 256 << 10, MimeTypes: []string{"image/svg+xml", "image/png", "image/webp"}},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
	)
	return app.Save(runtimes)
}

func runtimePresentationDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	for _, f := range runtimePresentationFields {
		runtimes.Fields.RemoveByName(f)
	}
	return app.Save(runtimes)
}
