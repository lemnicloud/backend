package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Namespace slugs, and the user handles they are copied from, are at most 24
// characters. A web service's hostname is <name>-<slug>, and that has to fit in
// one DNS label.
func init() {
	m.Register(slugLimitUp, slugLimitDown)
}

func slugLimitUp(app core.App) error {
	if err := setTextLimit(app, "namespaces", "slug", Slug, 24); err != nil {
		return err
	}
	return setTextLimit(app, "users", "handle", Slug, 24)
}

func slugLimitDown(app core.App) error {
	if err := setTextLimit(app, "users", "handle", DNSLabel, 63); err != nil {
		return err
	}
	return setTextLimit(app, "namespaces", "slug", DNSLabel, 63)
}

func setTextLimit(app core.App, collection, field, pattern string, max int) error {
	c, err := app.FindCollectionByNameOrId(collection)
	if err != nil {
		return err
	}
	f, ok := c.Fields.GetByName(field).(*core.TextField)
	if !ok {
		return nil
	}
	f.Pattern = pattern
	f.Max = max
	return app.Save(c)
}
