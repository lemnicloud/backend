package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Volume names are not hostnames. Hyphens and underscores are both allowed in the
// middle; the ZFS dataset is named with the volume's id.
func init() {
	m.Register(volumeNamesUp, volumeNamesDown)
}

const volumeName = `^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?$`

func volumeNamesUp(app core.App) error {
	return setVolumeNamePattern(app, volumeName)
}

func volumeNamesDown(app core.App) error {
	return setVolumeNamePattern(app, DNSLabel)
}

func setVolumeNamePattern(app core.App, pattern string) error {
	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}
	field, ok := volumes.Fields.GetByName("name").(*core.TextField)
	if !ok {
		return nil
	}
	field.Pattern = pattern
	return app.Save(volumes)
}
