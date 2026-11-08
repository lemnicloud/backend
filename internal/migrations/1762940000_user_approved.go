package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// approved is the operator's grant to create and change things. It replaces verified for
// that purpose: PocketBase sets verified itself on email confirmation, password reset, email
// change, OTP and OAuth2, so a user can reach it without an operator. Users can read approved,
// and a request hook keeps them from writing it. Accounts that were verified stay allowed.
func init() {
	m.Register(userApprovedUp, userApprovedDown)
}

func userApprovedUp(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.Add(&core.BoolField{Name: "approved"})
	if err := app.Save(users); err != nil {
		return err
	}
	_, err = app.DB().NewQuery(`UPDATE users SET approved = verified`).Execute()
	return err
}

func userApprovedDown(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	users.Fields.RemoveByName("approved")
	return app.Save(users)
}
