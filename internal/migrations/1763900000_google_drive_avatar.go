package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The Google account's profile picture, shown beside a Drive connection.
func init() {
	m.Register(backupConnectionAvatarUp, backupConnectionAvatarDown)
}

func backupConnectionAvatarUp(app core.App) error {
	connections, err := app.FindCollectionByNameOrId("backup_connections")
	if err != nil {
		return err
	}
	connections.Fields.Add(&core.TextField{Name: "avatar_url", Max: 512})
	return app.Save(connections)
}

func backupConnectionAvatarDown(app core.App) error {
	connections, err := app.FindCollectionByNameOrId("backup_connections")
	if err != nil {
		return err
	}
	connections.Fields.RemoveByName("avatar_url")
	return app.Save(connections)
}
