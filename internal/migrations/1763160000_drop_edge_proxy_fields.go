package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Proxy trust is set in caddy_apps, on the rendered http servers.
func init() {
	m.Register(dropEdgeProxyFieldsUp, dropEdgeProxyFieldsDown)
}

func dropEdgeProxyFieldsUp(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.RemoveByName("trusted_proxies")
	edges.Fields.RemoveByName("client_ip_header")
	return app.Save(edges)
}

func dropEdgeProxyFieldsDown(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(
		&core.JSONField{Name: "trusted_proxies"},
		&core.TextField{Name: "client_ip_header"},
	)
	return app.Save(edges)
}
