package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A service runs as one or more cells: a cell is the smallest unit of deployment, one jail.
// The jail fields move from services to the new cells collection, and services get a count.
func init() {
	m.Register(cellsUp, cellsDown)
}

func cellsUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	for _, f := range []string{"runner", "placed_resources", "actual_state", "ip", "ready_at", "restarts", "last_exit_reason"} {
		services.Fields.RemoveByName(f)
	}
	// "release" stays on the service: the release its cells should run.
	services.Fields.Add(&core.NumberField{Name: "cell_count", OnlyInt: true, Min: types.Pointer(0.0), Max: types.Pointer(100.0)})
	if err := app.Save(services); err != nil {
		return err
	}
	// Existing services ran as exactly one jail.
	if _, err := app.DB().NewQuery("UPDATE services SET cell_count = 1").Execute(); err != nil {
		return err
	}

	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	cells := core.NewBaseCollection("cells")
	tenantRules(cells, false)
	cells.Fields.Add(
		&core.RelationField{Name: "service", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "release", CollectionId: releases.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "runner", CollectionId: runners.Id, MaxSelect: 1},
		// 0..cell_count-1. During a rollout a slot briefly has an old and a new cell.
		&core.NumberField{Name: "slot", OnlyInt: true, Min: types.Pointer(0.0)},
		&core.RelationField{Name: "tier", CollectionId: tiers.Id, Required: true, MaxSelect: 1},
		&core.JSONField{Name: "placed_resources"},
		&core.SelectField{Name: "desired_state", Required: true, MaxSelect: 1, Values: []string{"running", "stopped"}},
		&core.SelectField{Name: "actual_state", MaxSelect: 1, Values: []string{"pending", "starting", "running", "stopping", "stopped", "failed"}},
		&core.TextField{Name: "ip"},
		&core.DateField{Name: "ready_at"},
		&core.NumberField{Name: "restarts", OnlyInt: true},
		&core.TextField{Name: "last_exit_reason"},
	)
	addTimestamps(cells)
	cells.AddIndex("idx_cells_service", false, "service", "")
	cells.AddIndex("idx_cells_runner", false, "runner", "")
	return app.Save(cells)
}

func cellsDown(app core.App) error {
	if c, err := app.FindCollectionByNameOrId("cells"); err == nil {
		if err := app.Delete(c); err != nil {
			return err
		}
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("cell_count")
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	services.Fields.Add(
		&core.RelationField{Name: "runner", CollectionId: runners.Id, MaxSelect: 1},
		&core.JSONField{Name: "placed_resources"},
		&core.SelectField{Name: "actual_state", MaxSelect: 1, Values: []string{"pending", "starting", "running", "stopping", "stopped", "failed"}},
		&core.TextField{Name: "ip"},
		&core.DateField{Name: "ready_at"},
		&core.NumberField{Name: "restarts", OnlyInt: true},
		&core.TextField{Name: "last_exit_reason"},
	)
	return app.Save(services)
}
