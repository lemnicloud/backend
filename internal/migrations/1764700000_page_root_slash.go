package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Page roots start with "/": "static" becomes "/static" and the top level is "/". The
// platform package normalizes every save the same way; this rewrites the stored ones.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery("UPDATE pages SET root = '/' || root WHERE root NOT LIKE '/%'").Execute()
		return err
	}, func(app core.App) error {
		_, err := app.DB().NewQuery("UPDATE pages SET root = substr(root, 2) WHERE root LIKE '/%'").Execute()
		return err
	})
}
