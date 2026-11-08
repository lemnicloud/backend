package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Shared namespaces have their own picture. Personal namespaces show the user's
// picture, and system namespaces have none. The console enforces that. This
// field is the shared namespace's file.
func init() {
	m.Register(namespaceAvatarUp, namespaceAvatarDown)
}

func namespaceAvatarUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.FileField{
		Name:      "avatar",
		MaxSelect: 1,
		MaxSize:   5 << 20,
		MimeTypes: []string{"image/jpeg", "image/png", "image/svg+xml", "image/gif", "image/webp"},
	})
	return app.Save(namespaces)
}

func namespaceAvatarDown(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("avatar")
	return app.Save(namespaces)
}
