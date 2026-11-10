package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A compiled service publishes one file. The runtime fields are presentation only:
// they choose the new-service default and the path examples, and they do not rebuild a template.
func init() {
	m.Register(compiledServicesUp, compiledServicesDown)
}

func compiledServicesUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.BoolField{Name: "compiled_default"},
		&core.TextField{Name: "target_binary_example", Max: 1024},
		&core.TextField{Name: "target_binary_example_editor", Max: 1024},
	)
	if err := app.Save(runtimes); err != nil {
		return err
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(
		&core.BoolField{Name: "compiled"},
		&core.TextField{Name: "target_binary", Max: 1024},
	)
	if err := app.Save(services); err != nil {
		return err
	}

	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.BoolField{Name: "compiled"},
		&core.TextField{Name: "target_binary", Max: 1024},
	)
	return app.Save(releases)
}

func compiledServicesDown(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("target_binary")
	releases.Fields.RemoveByName("compiled")
	if err := app.Save(releases); err != nil {
		return err
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("target_binary")
	services.Fields.RemoveByName("compiled")
	if err := app.Save(services); err != nil {
		return err
	}

	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("target_binary_example_editor")
	runtimes.Fields.RemoveByName("target_binary_example")
	runtimes.Fields.RemoveByName("compiled_default")
	return app.Save(runtimes)
}
