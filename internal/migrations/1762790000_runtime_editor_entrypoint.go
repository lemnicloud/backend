package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A runtime can provide the command that accompanies its single-file editor example.
// This is a presentation default only; changing it does not rebuild the runtime.
func init() {
	m.Register(runtimeEditorEntrypointUp, runtimeEditorEntrypointDown)
}

func runtimeEditorEntrypointUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "example_entrypoint_editor", Max: 200})
	return app.Save(runtimes)
}

func runtimeEditorEntrypointDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("example_entrypoint_editor")
	return app.Save(runtimes)
}
