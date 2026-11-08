package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// An application's required_mount_path is the directory under /srv its volume uses.
// Empty means the person creating the service chooses the path.
func init() {
	m.Register(requiredMountPathUp, requiredMountPathDown)
}

func requiredMountPathUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "required_mount_path", Max: 255})
	return app.Save(runtimes)
}

func requiredMountPathDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("required_mount_path")
	return app.Save(runtimes)
}
