package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(runtimeUpstreamVersionUp, runtimeUpstreamVersionDown) }

func runtimeUpstreamVersionUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "version", Max: 128, Pattern: `^[A-Za-z0-9][A-Za-z0-9._+,-]*$`})
	return app.Save(runtimes)
}

func runtimeUpstreamVersionDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("version")
	return app.Save(runtimes)
}
