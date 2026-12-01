package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// OAuth sessions no longer keep their own namespace choices. The connection's key holds them
// for every session, which the collection rules can enforce.
func init() {
	m.Register(func(app core.App) error {
		sessions, err := app.FindCollectionByNameOrId("oauth_sessions")
		if err != nil {
			return err
		}
		sessions.Fields.RemoveByName("constraints")
		return app.Save(sessions)
	}, func(app core.App) error {
		sessions, err := app.FindCollectionByNameOrId("oauth_sessions")
		if err != nil {
			return err
		}
		sessions.Fields.Add(&core.JSONField{Name: "constraints", MaxSize: 8192, Hidden: true})
		return app.Save(sessions)
	})
}
