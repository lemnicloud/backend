package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// When set, the new-service form copies example_build_script into the build script
// instead of showing it as a placeholder. Presentation only.
func init() {
	m.Register(runtimeBuildScriptPrefillUp, runtimeBuildScriptPrefillDown)
}

func runtimeBuildScriptPrefillUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.BoolField{Name: "example_build_script_prefill"})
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
