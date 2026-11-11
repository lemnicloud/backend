package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() { m.Register(volumeSnapshotsUp, volumeSnapshotsDown) }
func volumeSnapshotsUp(app core.App) error {
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	volumes.Fields.Add(&core.TextField{Name: "restore_snapshot", Max: 15}, &core.NumberField{Name: "snapshot_used_bytes", OnlyInt: true}, &core.NumberField{Name: "live_used_bytes", OnlyInt: true})
	if err = app.Save(volumes); err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	snapshots := core.NewBaseCollection("volume_snapshots")
	tenantRules(snapshots, false) // Mutations are only through the authorized snapshot routes.
	snapshots.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "volume", CollectionId: volumes.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "runner", CollectionId: runners.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Max: 100},
		&core.SelectField{Name: "desired_state", Required: true, MaxSelect: 1, Values: []string{"present", "deleted"}},
		&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"pending", "ready", "failed"}},
		&core.TextField{Name: "last_error"},
		&core.BoolField{Name: "captured"},
		&core.NumberField{Name: "referenced_bytes", OnlyInt: true},
		&core.NumberField{Name: "unique_bytes", OnlyInt: true},
		&core.NumberField{Name: "size_mb", OnlyInt: true},
	)
	addTimestamps(snapshots)
	snapshots.AddIndex("idx_volume_snapshots_volume", false, "volume", "")
	snapshots.AddIndex("idx_volume_snapshots_runner", false, "runner", "")
	return app.Save(snapshots)
}
func volumeSnapshotsDown(app core.App) error {
	c, err := app.FindCollectionByNameOrId("volume_snapshots")
	if err != nil {
		return err
	}
	if err = app.Delete(c); err != nil {
		return err
	}
	c, err = app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	for _, f := range []string{"restore_snapshot", "snapshot_used_bytes", "live_used_bytes"} {
		c.Fields.RemoveByName(f)
	}
	return app.Save(c)
}
