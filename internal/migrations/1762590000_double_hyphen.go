package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The public hostname joins the service name and the namespace slug with "--".
// Slugs and handles cannot contain that sequence, and a service name stops at
// 37 characters so the whole label still fits in 63.
func init() {
	m.Register(doubleHyphenUp, doubleHyphenDown)
}

func doubleHyphenUp(app core.App) error {
	// The name pattern as it was then; see 1762600000 for the current one.
	if err := setTextLimit(app, "services", "name", `^[a-z0-9]([a-z0-9-]{0,35}[a-z0-9])?$`, 37); err != nil {
		return err
	}
	if err := setTextLimit(app, "namespaces", "slug", Slug, 24); err != nil {
		return err
	}
	return setTextLimit(app, "users", "handle", Slug, 24)
}

func doubleHyphenDown(app core.App) error {
	const previousSlug = `^[a-z0-9]([a-z0-9-]{0,22}[a-z0-9])?$`
	const previousName = `^[a-z0-9]([a-z0-9-]{0,36}[a-z0-9])?$`
	if err := setTextLimit(app, "users", "handle", previousSlug, 24); err != nil {
		return err
	}
	if err := setTextLimit(app, "namespaces", "slug", previousSlug, 24); err != nil {
		return err
	}
	return setTextLimit(app, "services", "name", previousName, 38)
}
