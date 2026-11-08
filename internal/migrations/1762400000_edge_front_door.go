package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// An edge can sit behind a proxy such as Cloudflare: it serves angelcloud's hostnames with
// certificate files (for example a Cloudflare origin certificate), takes the client's address
// from a header the trusted proxy sets, and routes the console hostname to the backend.
func init() {
	m.Register(edgeFrontDoorUp, edgeFrontDoorDown)
}

var edgeFrontDoorFields = []string{"tls_certificate", "tls_key", "trusted_proxies", "client_ip_header", "console_upstream"}

func edgeFrontDoorUp(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(
		// Paths on the edge host. When both are set, they replace on-demand certificates.
		&core.TextField{Name: "tls_certificate"},
		&core.TextField{Name: "tls_key"},
		// CIDRs whose client_ip_header is believed, for example Cloudflare's ranges.
		&core.JSONField{Name: "trusted_proxies"},
		&core.TextField{Name: "client_ip_header"},
		// host:port of the backend as the edge reaches it, for the console hostname.
		&core.TextField{Name: "console_upstream"},
	)
	return app.Save(edges)
}

func edgeFrontDoorDown(app core.App) error {
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	for _, f := range edgeFrontDoorFields {
		edges.Fields.RemoveByName(f)
	}
	return app.Save(edges)
}
