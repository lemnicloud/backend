package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A service is exactly one jail. The separate instances collection and the service's
// count go away; the jail's placement and state live on the service record itself.
func init() {
	m.Register(oneJailUp, oneJailDown)
}

// Fields on services that only the backend and runners write.
var jailFields = []string{"runner", "release", "placed_resources", "actual_state", "ip", "ready_at", "restarts", "last_exit_reason"}

func oneJailUp(app core.App) error {
	if instances, err := app.FindCollectionByNameOrId("instances"); err == nil {
		if err := app.Delete(instances); err != nil {
			return err
		}
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	// Each runner's /24 is split into one /31 per jail.
	if f := runners.Fields.GetByName("instance_subnet"); f != nil {
		f.SetName("jail_subnet")
		if err := app.Save(runners); err != nil {
			return err
		}
	}
	services.Fields.RemoveByName("count")
	services.Fields.Add(
		&core.SelectField{Name: "desired_state", MaxSelect: 1, Values: []string{"running", "stopped"}},
		&core.RelationField{Name: "runner", CollectionId: runners.Id, MaxSelect: 1},
		&core.RelationField{Name: "release", CollectionId: releases.Id, MaxSelect: 1},
		&core.JSONField{Name: "placed_resources"},
		&core.SelectField{Name: "actual_state", MaxSelect: 1, Values: []string{"pending", "starting", "running", "stopping", "stopped", "failed"}},
		&core.TextField{Name: "ip"},
		&core.DateField{Name: "ready_at"},
		&core.NumberField{Name: "restarts", OnlyInt: true},
		&core.TextField{Name: "last_exit_reason"},
	)
	return app.Save(services)
}

func oneJailDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	for _, f := range append(jailFields, "desired_state") {
		services.Fields.RemoveByName(f)
	}
	services.Fields.Add(&core.NumberField{Name: "count", OnlyInt: true, Min: types.Pointer(0.0)})
	if err := app.Save(services); err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	if f := runners.Fields.GetByName("jail_subnet"); f != nil {
		f.SetName("instance_subnet")
	}
	return app.Save(runners)
}
