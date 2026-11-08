package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Tiers drop disk_write_iops. rctl's writeiops counts write calls, not disk operations
// (ZFS batches writes), so it mostly throttled services that log a lot. disk_write_mbps
// covers bulk writes.
func init() {
	m.Register(dropTierWriteIOPSUp, dropTierWriteIOPSDown)
}

func dropTierWriteIOPSUp(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.RemoveByName("disk_write_iops")
	return app.Save(tiers)
}

func dropTierWriteIOPSDown(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.Add(&core.NumberField{Name: "disk_write_iops", OnlyInt: true, Min: types.Pointer(1.0)})
	return app.Save(tiers)
}
