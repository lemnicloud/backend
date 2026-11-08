package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// namespace_creator lets one user create shared namespaces while
// namespaces.user_creation is off. Operators set it. Users cannot.
func init() {
	m.Register(namespaceCreatorUp, namespaceCreatorDown)
}

func namespaceCreatorUp(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.Add(&core.BoolField{Name: "namespace_creator", Hidden: true})
	return app.Save(users)
}

func namespaceCreatorDown(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.RemoveByName("namespace_creator")
	return app.Save(users)
}
