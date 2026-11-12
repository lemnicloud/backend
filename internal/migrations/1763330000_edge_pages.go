package migrations

import (
	_ "embed"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The pages the edge serves in place of Caddy's plain-text errors: one for a hostname no service
// answers, one for a service that is down or restarting. Each is a complete HTML page with nothing
// to fetch, since whatever it would fetch may be what is down. Operators can edit or empty the
// rows; an empty value brings back the plain-text responses. A page already set is kept.
//
// Caddy expands its placeholders in a response body, so a page must not contain { or } other
// than in CSS rules, nor a backslash before either.
var (
	//go:embed edge_pages/not_found.html
	edgePageNotFound string
	//go:embed edge_pages/unavailable.html
	edgePageUnavailable string
)

var edgePages = map[string]*string{
	"edge.page_not_found":   &edgePageNotFound,
	"edge.page_unavailable": &edgePageUnavailable,
}

func init() { m.Register(edgePagesUp, edgePagesDown) }

func edgePagesUp(app core.App) error {
	col, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		return err
	}
	for key, page := range edgePages {
		set, err := app.CountRecords("platform_config", dbx.HashExp{"key": key, "scope": "global"})
		if err != nil {
			return err
		}
		if set > 0 {
			continue
		}
		r := core.NewRecord(col)
		r.Set("key", key)
		r.Set("scope", "global")
		r.Set("value", *page)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}

func edgePagesDown(app core.App) error {
	for key := range edgePages {
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": key})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := app.Delete(r); err != nil {
				return err
			}
		}
	}
	return nil
}
