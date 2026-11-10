package migrations

import (
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The verification link opens the console. PocketBase's default opens the admin UI.
const (
	adminVerificationLink   = core.EmailPlaceholderAppURL + "/_/#/auth/confirm-verification/" + core.EmailPlaceholderToken
	consoleVerificationLink = core.EmailPlaceholderAppURL + "/app/confirm-verification?token=" + core.EmailPlaceholderToken
)

func init() {
	m.Register(func(app core.App) error {
		return swapVerificationLink(app, adminVerificationLink, consoleVerificationLink)
	}, func(app core.App) error {
		return swapVerificationLink(app, consoleVerificationLink, adminVerificationLink)
	})
}

func swapVerificationLink(app core.App, from, to string) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	body := users.VerificationTemplate.Body
	if !strings.Contains(body, from) {
		return nil
	}
	users.VerificationTemplate.Body = strings.ReplaceAll(body, from, to)
	return app.Save(users)
}
