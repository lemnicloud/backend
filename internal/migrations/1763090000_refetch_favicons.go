package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Favicons are now read on a service's own custom domains too. Checks made before that, which
// found nothing on a service that redirects to its domain, are fetched again on the next request.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`UPDATE services SET favicon_fetched_at = ''`).Execute()
		return err
	}, nil)
}
