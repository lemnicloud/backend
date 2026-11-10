package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Scratch space per cell, in MB. Empty uses a quarter of memory_mb, capped at 256.
func init() {
	m.Register(tierTmpfsUp, tierTmpfsDown)
}

func tierTmpfsUp(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.Add(&core.NumberField{
		Name:    "tmpfs_mb",
		OnlyInt: true,
		Min:     types.Pointer(1.0),
		Help:    "Scratch (/tmp and /var/tmp) per cell, in MB. Empty uses a quarter of memory_mb, capped at 256.",
	})
	return app.Save(tiers)
}

func tierTmpfsDown(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.RemoveByName("tmpfs_mb")
	return app.Save(tiers)
}
