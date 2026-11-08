package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A web service's public hostname is <name>-<namespace slug>, so the name only has
// to be unique inside its namespace, and it has to leave room for a 24-character slug.
func init() {
	m.Register(serviceHostsUp, serviceHostsDown)
}

func serviceHostsUp(app core.App) error {
	// The name pattern as it was then; see 1762600000 for the current one.
	return setServiceNames(app, `^[a-z0-9]([a-z0-9-]{0,35}[a-z0-9])?$`, 38, "idx_services_name", "idx_services_namespace_name", "namespace, name")
}

func serviceHostsDown(app core.App) error {
	// Restoring the global unique index fails if two namespaces share a name.
	return setServiceNames(app, DNSLabel, 63, "idx_services_namespace_name", "idx_services_name", "name")
}

func setServiceNames(app core.App, pattern string, max int, remove, add, columns string) error {
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	name, ok := services.Fields.GetByName("name").(*core.TextField)
	if !ok {
		return nil
	}
	name.Pattern = pattern
	name.Max = max
	services.RemoveIndex(remove)
	services.AddIndex(add, true, columns, "")
	return app.Save(services)
}
