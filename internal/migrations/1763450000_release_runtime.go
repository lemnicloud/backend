package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A release keeps the runtime, pool, and version number it was built with.
// Deleting a runtime_versions row clears runtime_version. These copies remain.
func init() { m.Register(releaseRuntimeUp, releaseRuntimeDown) }

func releaseRuntimeUp(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.RelationField{Name: "runtime", CollectionId: runtimes.Id, MaxSelect: 1},
		&core.RelationField{Name: "pool", CollectionId: pools.Id, MaxSelect: 1},
		&core.NumberField{Name: "runtime_version_number", OnlyInt: true},
	)
	if err := app.Save(releases); err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`
		UPDATE releases
		SET runtime = (SELECT runtime FROM runtime_versions WHERE id = releases.runtime_version),
		    pool = (SELECT pool FROM runtime_versions WHERE id = releases.runtime_version),
		    runtime_version_number = (SELECT version FROM runtime_versions WHERE id = releases.runtime_version)
		WHERE runtime_version != ''`).Execute()
	return err
}

func releaseRuntimeDown(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("runtime")
	releases.Fields.RemoveByName("pool")
	releases.Fields.RemoveByName("runtime_version_number")
	return app.Save(releases)
}
