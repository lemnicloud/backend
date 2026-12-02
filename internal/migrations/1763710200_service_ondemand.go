package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(serviceOnDemandUp, serviceOnDemandDown)
}

func serviceOnDemandUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.BoolField{Name: "ondemand"}, &core.DateField{Name: "waking_since"})
	if err := app.Save(services); err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`CREATE TABLE ondemand_cell_minimums(cell TEXT PRIMARY KEY, service TEXT NOT NULL, tier TEXT NOT NULL, namespace TEXT NOT NULL, name TEXT NOT NULL, tier_name TEXT NOT NULL, until_ms INTEGER NOT NULL)`).Execute()
	return err
}

func serviceOnDemandDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	if _, err := app.DB().NewQuery("DROP TABLE ondemand_cell_minimums").Execute(); err != nil {
		return err
	}
	services.Fields.RemoveByName("ondemand")
	services.Fields.RemoveByName("waking_since")
	return app.Save(services)
}
