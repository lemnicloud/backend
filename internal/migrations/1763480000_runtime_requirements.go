package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Advisory runtime requirements for the new-service form. A runtime can ask for a
// private network and for services of named runtimes on that network. Not part of
// the template, so changing it never queues a build. Service creation does not
// enforce it.
func init() {
	m.Register(runtimeRequirementsUp, runtimeRequirementsDown)
}

func runtimeRequirementsUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.JSONField{Name: "requirements"})
	return app.Save(runtimes)
}

func runtimeRequirementsDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("requirements")
	return app.Save(runtimes)
}
