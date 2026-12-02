package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(runtimeOnDemandUp, runtimeOnDemandDown)
}

func runtimeOnDemandUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.BoolField{Name: "ondemand"})
	return app.Save(runtimes)
}

func runtimeOnDemandDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("ondemand")
	return app.Save(runtimes)
}
