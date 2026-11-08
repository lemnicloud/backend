package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Editor services keep one user-authored file on the service. A release copies the file so
// editing the service only affects the next deploy, just like entrypoint and build_script.
func init() {
	m.Register(editorSourceUp, editorSourceDown)
}

func editorSourceUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(
		&core.TextField{Name: "source_filename", Max: 128},
		&core.TextField{Name: "source_code", Max: 512000},
	)
	if err := app.Save(services); err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.TextField{Name: "source_filename", Max: 128},
		// The runner receives this through the internal watch API. Collection responses do not
		// need to repeat the full source snapshot for every release.
		&core.TextField{Name: "source_code", Max: 512000, Hidden: true},
	)
	return app.Save(releases)
}

func editorSourceDown(app core.App) error {
	for _, name := range []string{"releases", "services"} {
		collection, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return err
		}
		collection.Fields.RemoveByName("source_filename")
		collection.Fields.RemoveByName("source_code")
		if err := app.Save(collection); err != nil {
			return err
		}
	}
	return nil
}
