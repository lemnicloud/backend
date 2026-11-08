package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Volumes: persistent storage a namespace owns. A volume lives on one runner of its pool
// (model), as a thinly provisioned ZFS dataset, and is attached to at most one service at a
// time, mounted read-write at a path under /srv. A service with a volume runs at most one cell.
func init() {
	m.Register(volumesUp, volumesDown)
}

func volumesUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}

	volumes := core.NewBaseCollection("volumes")
	tenantRules(volumes, true)
	volumes.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		// The model it lives in; only services of that model can attach it.
		&core.RelationField{Name: "pool", CollectionId: pools.Id, Required: true, MaxSelect: 1},
		// The size is a cap (refquota), not a reservation: space is used as data is written.
		&core.NumberField{Name: "size_mb", Required: true, OnlyInt: true, Min: types.Pointer(1.0)},
		// The service it's attached to, and where: a path under /srv, for example "uploads".
		&core.RelationField{Name: "service", CollectionId: services.Id, MaxSelect: 1},
		&core.TextField{Name: "mount_path", Max: 255},
		// Written by the backend: the runner it lives on, and whether it should exist.
		&core.RelationField{Name: "runner", CollectionId: runners.Id, MaxSelect: 1},
		&core.SelectField{Name: "desired_state", MaxSelect: 1, Values: []string{"present", "deleted"}},
		// Reported by the runner.
		&core.SelectField{Name: "status", MaxSelect: 1, Values: []string{"pending", "ready", "failed"}},
		&core.NumberField{Name: "used_bytes", OnlyInt: true},
		&core.TextField{Name: "last_error"},
	)
	addTimestamps(volumes)
	volumes.AddIndex("idx_volumes_namespace_name", true, "namespace, name", "")
	volumes.AddIndex("idx_volumes_runner", false, "runner", "")
	volumes.AddIndex("idx_volumes_service", false, "service", "")
	if err := app.Save(volumes); err != nil {
		return err
	}

	// The volumes a cell was created with ([{volume, path}]): a different set means new cells.
	cells, err := app.FindCollectionByNameOrId("cells")
	if err != nil {
		return err
	}
	cells.Fields.Add(&core.JSONField{Name: "mounts"})
	return app.Save(cells)
}

func volumesDown(app core.App) error {
	cells, err := app.FindCollectionByNameOrId("cells")
	if err != nil {
		return err
	}
	cells.Fields.RemoveByName("mounts")
	if err := app.Save(cells); err != nil {
		return err
	}
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	return app.Delete(volumes)
}
