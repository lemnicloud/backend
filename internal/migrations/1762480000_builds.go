package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Builds: a service can have a build script, run after each checkout in a throwaway jail
// of its runtime. Each release keeps the script it was deployed with and the tail of its
// build log, and gets a "building" status between checking out and ready.
func init() {
	m.Register(buildsUp, buildsDown)
}

func buildsUp(app core.App) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.TextField{Name: "build_script", Max: 20000})
	if err := app.Save(services); err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.TextField{Name: "build_script", Max: 20000},
		&core.TextField{Name: "build_log", Max: 65536},
	)
	if f, ok := releases.Fields.GetByName("status").(*core.SelectField); ok {
		f.Values = []string{"queued", "checking_out", "building", "ready", "failed"}
	}
	return app.Save(releases)
}

func buildsDown(app core.App) error {
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("build_script")
	releases.Fields.RemoveByName("build_log")
	if f, ok := releases.Fields.GetByName("status").(*core.SelectField); ok {
		f.Values = []string{"queued", "checking_out", "ready", "failed"}
	}
	if err := app.Save(releases); err != nil {
		return err
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("build_script")
	return app.Save(services)
}
