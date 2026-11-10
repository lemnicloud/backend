package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// example_build_script_prefill started as text. It is a bool: when set, the
// example build script is copied into the field instead of used as a placeholder.
func init() {
	m.Register(buildScriptPrefillBoolUp, buildScriptPrefillBoolDown)
}

func buildScriptPrefillBoolUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	if _, ok := runtimes.Fields.GetByName("example_build_script_prefill").(*core.BoolField); ok {
		return nil
	}
	runtimes.Fields.RemoveByName("example_build_script_prefill")
	runtimes.Fields.Add(&core.BoolField{Name: "example_build_script_prefill"})
	return app.Save(runtimes)
}

func buildScriptPrefillBoolDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("example_build_script_prefill")
	runtimes.Fields.Add(&core.TextField{Name: "example_build_script_prefill", Max: 20000})
	return app.Save(runtimes)
}
