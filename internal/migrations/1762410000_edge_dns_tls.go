package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// An edge can get one wildcard certificate for the services domain through ACME's DNS
// challenge, for hosts that clients reach directly (no proxy terminating TLS in front).
func init() {
	m.Register(edgeDNSTLSUp, edgeDNSTLSDown)
}

func edgeDNSTLSUp(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(
		// A Caddy DNS provider module config, for example
		// {"name": "cloudflare", "api_token": "{env.CLOUDFLARE_API_TOKEN}"}. Secrets stay on the
		// edge host as environment variables; only the placeholder is stored here.
		&core.JSONField{Name: "tls_dns_provider"},
		&core.EmailField{Name: "acme_email"},
	)
	return app.Save(edges)
}

func edgeDNSTLSDown(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.RemoveByName("tls_dns_provider")
	edges.Fields.RemoveByName("acme_email")
	return app.Save(edges)
}
