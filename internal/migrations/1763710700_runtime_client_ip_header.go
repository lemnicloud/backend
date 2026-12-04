package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(runtimeClientIPHeaderUp, runtimeClientIPHeaderDown)
}

// client_ip_header names a header kproxy sets to the client address on every request to a
// service of the runtime, besides X-Real-IP and X-Forwarded-For: CF-Connecting-IP for workerd.
func runtimeClientIPHeaderUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(&core.TextField{Name: "client_ip_header", Max: 64})
	return app.Save(runtimes)
}

func runtimeClientIPHeaderDown(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.RemoveByName("client_ip_header")
	return app.Save(runtimes)
}
