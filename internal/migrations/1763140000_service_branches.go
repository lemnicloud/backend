package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A branch is a service that deploys another Git branch of its parent's repository. parent is
// set when the branch is created and never changes. A parent can't be deleted while it has
// branches, so the relation never cascades.
//
// ref_missing_since is set when the service's Git branch is gone from its repository, and
// cleared when a fetch finds it again. A volume made for a branch from its parent's files names
// that volume in copy_from, so the runner fills it before it's ready.
func init() {
	m.Register(func(app core.App) error {
		services, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		services.Fields.Add(
			&core.RelationField{Name: "parent", CollectionId: services.Id, MaxSelect: 1},
			&core.DateField{Name: "ref_missing_since"},
		)
		services.AddIndex("idx_services_parent", false, "parent", "")
		if err := app.Save(services); err != nil {
			return err
		}
		volumes, err := app.FindCollectionByNameOrId("volumes")
		if err != nil {
			return err
		}
		volumes.Fields.Add(&core.TextField{Name: "copy_from", Max: 15})
		return app.Save(volumes)
	}, func(app core.App) error {
		services, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		services.RemoveIndex("idx_services_parent")
		services.Fields.RemoveByName("parent")
		services.Fields.RemoveByName("ref_missing_since")
		if err := app.Save(services); err != nil {
			return err
		}
		volumes, err := app.FindCollectionByNameOrId("volumes")
		if err != nil {
			return err
		}
		volumes.Fields.RemoveByName("copy_from")
		return app.Save(volumes)
	})
}
