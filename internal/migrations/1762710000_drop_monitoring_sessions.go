package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Grafana authentication now verifies the user's PocketBase auth token directly.
func init() {
	m.Register(dropMonitoringSessionsUp, dropMonitoringSessionsDown)
}

func dropMonitoringSessionsUp(app core.App) error {
	sessions, err := app.FindCollectionByNameOrId("monitoring_sessions")
	if err != nil {
		return err
	}
	return app.Delete(sessions)
}

func dropMonitoringSessionsDown(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	sessions := core.NewBaseCollection("monitoring_sessions")
	sessions.Fields.Add(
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
