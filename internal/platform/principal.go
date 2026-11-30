package platform

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// A request's principal is its auth record: a user in a console session, or an API key.
// A key belongs to one namespace and holds an access level instead of a role.

const apiKeysCollection = "api_keys"

// Access levels. Each includes the ones before it.
const (
	levelRead   = "read"
	levelWrite  = "write"
	levelDelete = "delete"
)

var accessLevels = []string{levelRead, levelWrite, levelDelete}

func levelRank(level string) int {
	for i, l := range accessLevels {
		if l == level {
			return i + 1
		}
	}
	return 0
}

// levelCovers reports whether a key at have may use an operation that needs want.
func levelCovers(have, want string) bool {
	return levelRank(have) > 0 && levelRank(have) >= levelRank(want)
}

func isAPIKey(auth *core.Record) bool {
	return auth != nil && auth.Collection().Name == apiKeysCollection
}

func isUser(auth *core.Record) bool {
	return auth != nil && auth.Collection().Name == "users"
}

// principalUserID is the user behind a request, for fields that record who did something.
// It is empty for an API key: activity records the key instead.
func principalUserID(auth *core.Record) string {
	if isUser(auth) {
		return auth.Id
	}
	return ""
}

// roleFieldLevel is the key level that matches a role list. Admin operations need Write:
// a key can do what an admin can, short of ownership changes, which need a user.
func roleFieldLevel(field string) string {
	if field == "readers" {
		return levelRead
	}
	return levelWrite
}

// canAccess reports whether a principal holds the access a role list grants in a namespace.
// For a key, that is its own namespace at the matching level. Delete is enforced by the
// route's declared level and the collection rules, not here.
func canAccess(app core.App, auth *core.Record, ns *core.Record, field string) bool {
	if ns == nil || auth == nil {
		return false
	}
	if isAPIKey(auth) {
		return auth.GetString("namespace") == ns.Id && levelCovers(auth.GetString("level"), roleFieldLevel(field))
	}
	if !isUser(auth) {
		return false
	}
	return hasNamespaceAccess(app, ns, auth.Id, field)
}

// canAccessID is canAccess for a namespace ID.
func canAccessID(app core.App, auth *core.Record, namespaceID, field string) bool {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	return err == nil && canAccess(app, auth, ns, field)
}

// principalRefs splits a principal into the relation values that record who acts:
// a user ID or an API key ID.
func principalRefs(auth *core.Record) (userID, keyID string) {
	if isAPIKey(auth) {
		return "", auth.Id
	}
	return principalUserID(auth), ""
}

// actingPrincipal loads who a webhook or schedule acts as: its key if it has one,
// otherwise its user.
func actingPrincipal(app core.App, userID, keyID string) (*core.Record, error) {
	if keyID != "" {
		return app.FindRecordById(apiKeysCollection, keyID)
	}
	return app.FindRecordById("users", userID)
}

// principalActive reports whether a principal may still act: an approved user, or a key
// whose namespace is usable.
func principalActive(app core.App, auth *core.Record) bool {
	if isAPIKey(auth) {
		return apiKeyUsable(app, auth) == nil
	}
	return isUser(auth) && auth.GetBool("approved")
}
