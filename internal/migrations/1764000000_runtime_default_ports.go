package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Additional listeners and path routes that a new service on this runtime starts
// with. The array position of a listener is its slot, starting at 1. Not part of
// the template, so changing it never queues a build.
func init() {
	m.Register(runtimeDefaultPortsUp, runtimeDefaultPortsDown)
}

func runtimeDefaultPortsUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.JSONField{Name: "default_additional_ports", MaxSize: 8192})
	return app.Save(runtimes)
}

func runtimeDefaultPortsDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("default_additional_ports")
	return app.Save(runtimes)
}
