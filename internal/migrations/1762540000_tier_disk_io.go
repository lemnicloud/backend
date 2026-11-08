package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Disk I/O limits per cell, as rctl throttles: disk_read_mbps (readbps), disk_write_mbps
// (writebps) and disk_write_iops (writeiops). Empty means no limit. There's no read IOPS
// limit: on ZFS, rctl's readiops doesn't hold reads back.
func init() {
	m.Register(tierDiskIOUp, tierDiskIODown)
}

var tierDiskIOFields = []string{"disk_read_mbps", "disk_write_mbps", "disk_write_iops"}

func tierDiskIOUp(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	for _, f := range tierDiskIOFields {
		tiers.Fields.Add(&core.NumberField{Name: f, OnlyInt: true, Min: types.Pointer(1.0)})
	}
	return app.Save(tiers)
}

func tierDiskIODown(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	for _, f := range tierDiskIOFields {
		tiers.Fields.RemoveByName(f)
	}
	return app.Save(tiers)
}
