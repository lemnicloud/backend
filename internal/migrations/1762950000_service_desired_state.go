package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Cells now follow a service's desired_state, so a service with none set keeps running.
func init() {
	m.Register(func(app core.App) error {
		_, err := app.DB().NewQuery(`UPDATE services SET desired_state = 'running' WHERE desired_state = ''`).Execute()
		return err
	}, func(core.App) error { return nil })
}
