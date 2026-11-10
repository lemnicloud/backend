package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The value copied into the build script when a runtime is selected. Presentation only.
func init() {
	m.Register(runtimeBuildScriptPrefillUp, runtimeBuildScriptPrefillDown)
}

func runtimeBuildScriptPrefillUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "example_build_script_prefill", Max: 20000})
	return app.Save(runtimes)
}

func runtimeBuildScriptPrefillDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("example_build_script_prefill")
	return app.Save(runtimes)
}
