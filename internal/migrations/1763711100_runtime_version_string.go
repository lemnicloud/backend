package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A runtime version records the runtime's own version it was built with, such as Bun's
// 1.4.5, and a release copies it, so a service shows the version it actually runs and
// keeps it after the runtime_versions row is deleted.
//
// Existing versions built from the runtime's current definition take its version; older
// ones can't be known and stay empty.
func init() { m.Register(runtimeVersionStringUp, runtimeVersionStringDown) }

func runtimeVersionStringUp(app core.App) error {
	versions, err := app.FindCollectionByNameOrId("runtime_versions")
	if err != nil {
		return err
	}
	versions.Fields.Add(&core.TextField{Name: "runtime_version", Max: 64})
	if err := app.Save(versions); err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(&core.TextField{Name: "runtime_version_string", Max: 64})
	if err := app.Save(releases); err != nil {
		return err
	}
	if _, err := app.DB().NewQuery(`
		UPDATE runtime_versions
		SET runtime_version = COALESCE((SELECT version FROM runtimes
			WHERE runtimes.id = runtime_versions.runtime AND runtimes.definition_hash = runtime_versions.definition_hash), '')`).Execute(); err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`
		UPDATE releases
		SET runtime_version_string = COALESCE((SELECT runtime_version FROM runtime_versions WHERE id = releases.runtime_version), '')
		WHERE runtime_version != ''`).Execute()
	return err
}

func runtimeVersionStringDown(app core.App) error {
	for _, c := range []struct{ collection, field string }{{"runtime_versions", "runtime_version"}, {"releases", "runtime_version_string"}} {
		col, err := app.FindCollectionByNameOrId(c.collection)
		if err != nil {
			return err
		}
		col.Fields.RemoveByName(c.field)
		if err := app.Save(col); err != nil {
			return err
		}
	}
	return nil
}
