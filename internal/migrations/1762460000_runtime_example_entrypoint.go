package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A runtime suggests a typical entrypoint (for example "bun server.ts"), shown as the
// placeholder of the Entrypoint input when the runtime is selected. Presentation only.
func init() {
	m.Register(runtimeExampleEntrypointUp, runtimeExampleEntrypointDown)
}

func runtimeExampleEntrypointUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "example_entrypoint", Max: 200})
	return app.Save(runtimes)
}

func runtimeExampleEntrypointDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("example_entrypoint")
	return app.Save(runtimes)
}
