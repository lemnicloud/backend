package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Each runner records the Git generation it has fetched. A single number made the first
// runner to finish hide the reset from every other runner. git_reset_error is the last
// reason a fetch failed, for the service's owner.
func init() {
	m.Register(gitRunnersUp, gitRunnersDown)
}

func gitRunnersUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.JSONField{Name: "git_runner_generations"})
	services.Fields.Add(&core.TextField{Name: "git_reset_error", Max: 300})
	return app.Save(services)
}

func gitRunnersDown(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("git_runner_generations")
	services.Fields.RemoveByName("git_reset_error")
	return app.Save(services)
}
