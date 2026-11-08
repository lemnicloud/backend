package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A runtime supplies the initial filename and code shown by the single-file editor, plus the
// build-script placeholder. These are presentation defaults only; changing them does not
// rebuild the runtime or alter services.
func init() {
	m.Register(runtimeExampleSourceUp, runtimeExampleSourceDown)
}

func runtimeExampleSourceUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.TextField{Name: "example_source_filename", Max: 128},
		&core.TextField{Name: "example_source_code", Max: 512000},
		&core.TextField{Name: "example_build_script", Max: 20000},
	)
	return app.Save(runtimes)
}

func runtimeExampleSourceDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("example_source_filename")
	runtimes.Fields.RemoveByName("example_source_code")
	runtimes.Fields.RemoveByName("example_build_script")
	return app.Save(runtimes)
}
