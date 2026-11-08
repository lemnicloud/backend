package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Each release keeps its own checkout. tree names the release whose dataset a cell mounts,
// and dataset says whether that checkout should stay. repo_quota_mb caps a namespace's
// repository datasets. Runners report how much of that cap they hold in repo_usage.
func init() {
	m.Register(repoDatasetsUp, repoDatasetsDown)
}

func repoDatasetsUp(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.TextField{Name: "tree"},
		&core.SelectField{Name: "dataset", MaxSelect: 1, Values: []string{"keep", "drop", "gone", "none"}},
	)
	if err := app.Save(releases); err != nil {
		return err
	}

	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.NumberField{Name: "repo_quota_mb", OnlyInt: true, Min: types.Pointer(-1.0)})
	if err := app.Save(namespaces); err != nil {
		return err
	}

	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	runners.Fields.Add(&core.JSONField{Name: "repo_usage"})
	return app.Save(runners)
}

func repoDatasetsDown(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("tree")
	releases.Fields.RemoveByName("dataset")
	if err := app.Save(releases); err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("repo_quota_mb")
	if err := app.Save(namespaces); err != nil {
		return err
	}
	runners, err := app.FindCollectionByNameOrId("runners")
	if err != nil {
		return err
	}
	runners.Fields.RemoveByName("repo_usage")
	return app.Save(runners)
}
