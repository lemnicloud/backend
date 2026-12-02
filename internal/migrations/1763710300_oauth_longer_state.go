package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// An authorization's state can be longer than 1 KB: Gemini sends about 1,100 characters.
func init() {
	limit := func(max int) func(core.App) error {
		return func(app core.App) error {
			requests, err := app.FindCollectionByNameOrId("oauth_requests")
			if err != nil {
				return err
			}
			field, ok := requests.Fields.GetByName("state").(*core.TextField)
			if !ok {
				return nil
			}
			field.Max = max
			return app.Save(requests)
		}
	}
	m.Register(limit(4096), limit(1024))
}
