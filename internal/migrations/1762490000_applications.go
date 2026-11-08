package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Applications: ready-to-use software (PostgreSQL, for example) defined as runtimes. An
// application runtime brings its own entrypoint, which services can't override, a default
// port, and whether that port is private: reachable only from the service's network, with
// no public URL. Application services have no repository. Services get a "private" type
// for that, and a repository is no longer required.
func init() {
	m.Register(applicationsUp, applicationsDown)
}

func applicationsUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.BoolField{Name: "application"},
		&core.TextField{Name: "entrypoint", Max: 2000},
		&core.NumberField{Name: "default_port", OnlyInt: true, Min: types.Pointer(1.0), Max: types.Pointer(65535.0)},
		&core.BoolField{Name: "private"},
	)
	if err := app.Save(runtimes); err != nil {
		return err
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	if f, ok := services.Fields.GetByName("type").(*core.SelectField); ok {
		f.Values = []string{"web", "private", "worker", "cron"}
	}
	if f, ok := services.Fields.GetByName("repo_url").(*core.TextField); ok {
		f.Required = false // application services have none; a hook requires it for the rest
	}
	return app.Save(services)
}

func applicationsDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	for _, f := range []string{"application", "entrypoint", "default_port", "private"} {
		runtimes.Fields.RemoveByName(f)
	}
	if err := app.Save(runtimes); err != nil {
		return err
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	if f, ok := services.Fields.GetByName("type").(*core.SelectField); ok {
		f.Values = []string{"web", "worker", "cron"}
	}
	if f, ok := services.Fields.GetByName("repo_url").(*core.TextField); ok {
		f.Required = true
	}
	return app.Save(services)
}
