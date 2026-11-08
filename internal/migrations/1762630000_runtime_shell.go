package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A runtime's shell is the program a console session runs, for example /bin/sh.
// An empty shell means services on that runtime have no shell.
func init() {
	m.Register(runtimeShellUp, runtimeShellDown)
}

func runtimeShellUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "shell", Max: 200})
	return app.Save(runtimes)
}

func runtimeShellDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("shell")
	return app.Save(runtimes)
}
