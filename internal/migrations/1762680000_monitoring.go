package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Monitoring through Grafana: each namespace gets its own Grafana org and datasource,
// whose ids are kept on the namespace. A monitoring session maps the console's
// Grafana cookie to a user and namespace. Sessions are superuser-only.
func init() {
	m.Register(monitoringUp, monitoringDown)
}

func monitoringUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(
		&core.NumberField{Name: "grafana_org_id", OnlyInt: true, Min: types.Pointer(0.0), Hidden: true},
		&core.TextField{Name: "grafana_datasource_uid", Max: 40, Hidden: true},
	)
	if err := app.Save(namespaces); err != nil {
		return err
	}

	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	sessions := core.NewBaseCollection("monitoring_sessions")
	sessions.Fields.Add(
		// sha256 of the cookie value, hex.
		&core.TextField{Name: "token_hash", Required: true, Min: 64, Max: 64},
		&core.RelationField{Name: "user", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.DateField{Name: "expires", Required: true},
	)
	addTimestamps(sessions)
	sessions.AddIndex("idx_monitoring_sessions_token", true, "token_hash", "")
	sessions.AddIndex("idx_monitoring_sessions_expires", false, "expires", "")
	return app.Save(sessions)
}

func monitoringDown(app core.App) error {
	if c, err := app.FindCollectionByNameOrId("monitoring_sessions"); err == nil {
		if err := app.Delete(c); err != nil {
			return err
		}
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("grafana_org_id")
	namespaces.Fields.RemoveByName("grafana_datasource_uid")
	return app.Save(namespaces)
}
