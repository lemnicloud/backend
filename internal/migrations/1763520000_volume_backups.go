package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(volumeBackupsUp, volumeBackupsDown) }
func volumeBackupsUp(app core.App) error {
	ns, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	connections := core.NewBaseCollection("backup_connections")
	// Credentials are accessible only through authorized, redacted custom APIs.
	connections.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Max: 64},
		&core.TextField{Name: "provider", Required: true, Max: 32},
		&core.TextField{Name: "folder_id", Required: true, Max: 256},
		&core.TextField{Name: "token_sealed", Hidden: true, Max: 16384},
	)
	addTimestamps(connections)
	connections.AddIndex("idx_backup_connections_namespace", false, "namespace", "")
	if err = app.Save(connections); err != nil {
		return err
	}
	backups := core.NewBaseCollection("volume_backups")
	reader := `(` + readerRule + ` || (@request.auth.collectionName = "users" && @request.auth.superadmin = true))`
	backups.ListRule, backups.ViewRule = &reader, &reader
	backups.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "volume", Required: true, Max: 15},
		&core.TextField{Name: "snapshot", Required: true, Max: 15},
		&core.TextField{Name: "connection", Required: true, Max: 15},
		&core.TextField{Name: "provider", Required: true, Max: 32},
		&core.TextField{Name: "schedule_id", Required: true, Max: 15},
		&core.TextField{Name: "scheduled_run", Required: true, Max: 15},
		&core.TextField{Name: "filename", Required: true, Max: 200},
		&core.NumberField{Name: "keep_last", OnlyInt: true},
		&core.TextField{Name: "status", Required: true, Max: 20},
		&core.TextField{Name: "file_id", Max: 256},
		&core.NumberField{Name: "bytes", OnlyInt: true},
		&core.TextField{Name: "last_error", Max: 1000},
	)
	addTimestamps(backups)
	backups.AddIndex("idx_volume_backups_snapshot", true, "snapshot", "")
	backups.AddIndex("idx_volume_backups_status", false, "status", "")
	if err = app.Save(backups); err != nil {
		return err
	}
	snapshots, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return err
	}
	snapshots.Fields.Add(&core.BoolField{Name: "temporary"})
	return app.Save(snapshots)
}
func volumeBackupsDown(app core.App) error {
	snapshots, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return err
	}
	snapshots.Fields.RemoveByName("temporary")
	if err = app.Save(snapshots); err != nil {
		return err
	}
	for _, name := range []string{"volume_backups", "backup_connections"} {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return err
		}
		if err = app.Delete(c); err != nil {
			return err
		}
	}
	return nil
}
