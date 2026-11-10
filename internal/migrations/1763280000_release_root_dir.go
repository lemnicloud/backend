package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// releases.root_dir is the working directory at deploy time. Empty stays empty:
// those releases were stored before this field, and the next deploy builds again.
func init() {
	m.Register(releaseRootDirUp, releaseRootDirDown)
}

func releaseRootDirUp(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(&core.TextField{Name: "root_dir"})
	return app.Save(releases)
}

func releaseRootDirDown(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("root_dir")
	return app.Save(releases)
}
