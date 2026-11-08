package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Required environment variables: a runtime can name variables a service must set before
// it deploys. Each entry says whether the value has to be stored as a secret, and can
// carry a short description for the console. Not part of the template, so changing it
// never queues a build.
func init() {
	m.Register(requiredEnvsUp, requiredEnvsDown)
}

func requiredEnvsUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.JSONField{Name: "required_envs"})
	return app.Save(runtimes)
}

func requiredEnvsDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("required_envs")
	return app.Save(runtimes)
}
