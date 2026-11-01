package platform

import (
	"github.com/pocketbase/pocketbase/core"
)

// Only verified users change anything. An unverified user can sign in and look around (their
// personal namespace exists from sign-up), but can't create, change or delete resources or
// deploy until an operator verifies them in the admin dashboard.

// userWritableCollections are the collections users write through the records API. Releases,
// environment variables and the rest are written by the backend, behind deploy and putEnv.
var userWritableCollections = []string{"namespaces", "namespace_members", "services", "networks", "volumes"}

const unverifiedMessage = "Your account isn't verified yet. You can look around, but creating or changing anything waits until an administrator verifies it."

func (p *Platform) bindVerified() {
	check := func(e *core.RecordRequestEvent) error {
		if !verifiedOrNotUser(e.Auth) {
			return e.ForbiddenError(unverifiedMessage, nil)
		}
		return e.Next()
	}
	p.app.OnRecordCreateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordUpdateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordDeleteRequest(userWritableCollections...).BindFunc(check)
}

// verifiedOrNotUser is false only for a signed-in user who isn't verified. Superusers and
// requests without a user (refused by the collections' rules anyway) pass.
func verifiedOrNotUser(auth *core.Record) bool {
	return auth == nil || !auth.Collection().IsAuth() || auth.Collection().Name != "users" || auth.GetBool("verified")
}

// requireVerified wraps a route handler for users so an unverified one is refused.
func requireVerified(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if !verifiedOrNotUser(e.Auth) {
			return e.ForbiddenError(unverifiedMessage, nil)
		}
		return next(e)
	}
}
