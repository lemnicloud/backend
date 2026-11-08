package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A namespace's Grafana datasource is found by name in its org, so its uid isn't kept.
func init() {
	m.Register(dropGrafanaDatasourceUIDUp, dropGrafanaDatasourceUIDDown)
}

func dropGrafanaDatasourceUIDUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("grafana_datasource_uid")
	return app.Save(namespaces)
}

func dropGrafanaDatasourceUIDDown(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.TextField{Name: "grafana_datasource_uid", Max: 40, Hidden: true})
	return app.Save(namespaces)
}
