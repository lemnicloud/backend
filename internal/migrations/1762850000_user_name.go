package migrations

import (
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A user's name is required. Accounts that were created without one get their
// handle, so a later save still passes.
func init() {
	m.Register(userNameUp, userNameDown)
}

func userNameUp(app core.App) error {
	users, err := app.FindAllRecords("users")
	if err != nil {
		return err
	}
	for _, u := range users {
		if strings.TrimSpace(u.GetString("name")) != "" {
			continue
		}
		fallback := strings.TrimSpace(u.GetString("handle"))
		if fallback == "" {
			fallback = "user"
		}
		u.Set("name", fallback)
		if err := app.Save(u); err != nil {
			return err
		}
	}
	return setNameRequired(app, true)
}

func userNameDown(app core.App) error {
	return setNameRequired(app, false)
}

func setNameRequired(app core.App, required bool) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	name, ok := users.Fields.GetByName("name").(*core.TextField)
	if !ok {
		return nil
	}
	name.Required = required
	return app.Save(users)
}
