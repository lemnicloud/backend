package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// repo_orphans is when each service dataset a runner holds was first seen with no service.
// repo_drops is those past their grace period, which the runner is told to destroy.
func init() {
	m.Register(func(app core.App) error {
		runners, err := app.FindCollectionByNameOrId("runners")
		if err != nil {
			return err
		}
		runners.Fields.Add(&core.JSONField{Name: "repo_orphans", Hidden: true}, &core.JSONField{Name: "repo_drops", Hidden: true})
		return app.Save(runners)
	}, func(app core.App) error {
		runners, err := app.FindCollectionByNameOrId("runners")
		if err != nil {
			return err
		}
		runners.Fields.RemoveByName("repo_orphans")
		runners.Fields.RemoveByName("repo_drops")
		return app.Save(runners)
	})
}
