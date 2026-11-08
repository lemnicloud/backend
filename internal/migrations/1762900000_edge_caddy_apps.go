package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// caddy_apps holds extra Caddy apps, such as crowdsec, merged on every load.
func init() {
	m.Register(edgeCaddyAppsUp, edgeCaddyAppsDown)
}

func edgeCaddyAppsUp(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(&core.JSONField{Name: "caddy_apps"})
	return app.Save(edges)
}

func edgeCaddyAppsDown(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.RemoveByName("caddy_apps")
	return app.Save(edges)
}
