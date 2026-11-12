package platform

import (
	"slices"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Superadmins have namespace access without changing membership or denormalized roles.
// Approval, resource limits, and namespace invariants are enforced separately.
func isNamespaceSuperadmin(auth *core.Record) bool {
	return auth != nil && auth.Collection().Name == "users" && auth.GetBool("superadmin")
}

func namespaceSuperadmin(app core.App, userID string) bool {
	user, err := app.FindRecordById("users", userID)
	return err == nil && isNamespaceSuperadmin(user)
}

func hasNamespaceAccess(app core.App, ns *core.Record, userID, field string) bool {
	return ns != nil && userID != "" && (slices.Contains(ns.GetStringSlice(field), userID) || namespaceSuperadmin(app, userID))
}
