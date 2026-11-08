package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The repository cap uses the same field name as the other namespace limits.
func init() {
	m.Register(limitRepoUp, limitRepoDown)
}

func limitRepoUp(app core.App) error {
	return renameRepoQuota(app, "repo_quota_mb", "limit_repo_mb")
}

func limitRepoDown(app core.App) error {
	return renameRepoQuota(app, "limit_repo_mb", "repo_quota_mb")
}

func renameRepoQuota(app core.App, from, to string) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	if f := namespaces.Fields.GetByName(from); f != nil {
		f.SetName(to)
		return app.Save(namespaces)
	}
	return nil
}
