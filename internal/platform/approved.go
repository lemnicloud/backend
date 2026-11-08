package platform

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Only approved users change anything. Anyone else can sign in and look around (their personal
// namespace exists from sign-up), but can't create, change or delete resources or deploy until
// an operator approves them in the admin dashboard. This is not PocketBase's verified field,
// which users can reach on their own (see the user_approved migration).

// userWritableCollections are the collections users write through the records API. Releases,
// environment variables and the rest are written by the backend, behind deploy and putEnv.
var userWritableCollections = []string{"namespaces", "namespace_members", "services", "networks", "volumes"}

const unapprovedMessage = "Your account isn't approved yet. You can look around, but creating or changing anything waits until an administrator approves it."

func (p *Platform) bindApproved() {
	check := func(e *core.RecordRequestEvent) error {
		if !approvedOrNotUser(e.Auth) {
			return e.ForbiddenError(unapprovedMessage, nil)
		}
		return e.Next()
	}
	p.app.OnRecordCreateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordUpdateRequest(userWritableCollections...).BindFunc(check)
	p.app.OnRecordDeleteRequest(userWritableCollections...).BindFunc(check)
}

// approvedOrNotUser is false only for a signed-in user who isn't approved. Superusers and
// requests without a user (refused by the collections' rules anyway) pass.
func approvedOrNotUser(auth *core.Record) bool {
	return auth == nil || !auth.Collection().IsAuth() || auth.Collection().Name != "users" || auth.GetBool("approved")
}

// requireApproved wraps a route handler for users so an unapproved one is refused.
func requireApproved(next func(*core.RequestEvent) error) func(*core.RequestEvent) error {
	return func(e *core.RequestEvent) error {
		if !approvedOrNotUser(e.Auth) {
			return e.ForbiddenError(unapprovedMessage, nil)
		}
		return next(e)
	}
}
