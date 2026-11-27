package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Volume exports are billed by the uncompressed file data they archive. archived_bytes is
// the most any attempt of a run archived; charged marks a run whose cost was subtracted.
// logical_bytes is a volume's uncompressed live data, which estimates an export's cost.
func init() { m.Register(exportBillingUp, exportBillingDown) }

func exportBillingUp(app core.App) error {
	backups, err := app.FindCollectionByNameOrId("volume_backups")
	if err != nil {
		return err
	}
	backups.Fields.Add(
		&core.NumberField{Name: "archived_bytes", OnlyInt: true},
		&core.BoolField{Name: "charged", Hidden: true},
	)
	if err = app.Save(backups); err != nil {
		return err
	}
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	volumes.Fields.Add(&core.NumberField{Name: "logical_bytes", OnlyInt: true})
	return app.Save(volumes)
}

func exportBillingDown(app core.App) error {
	backups, err := app.FindCollectionByNameOrId("volume_backups")
	if err != nil {
		return err
	}
	backups.Fields.RemoveByName("archived_bytes")
	backups.Fields.RemoveByName("charged")
	if err = app.Save(backups); err != nil {
		return err
	}
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	volumes.Fields.RemoveByName("logical_bytes")
	return app.Save(volumes)
}
