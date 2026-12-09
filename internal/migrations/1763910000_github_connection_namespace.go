package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A GitHub connection belongs to its namespace, not to the member who authorized it.
// Removing that member must not revoke the namespace's connection.
func init() {
	m.Register(githubConnectionNamespaceUp, githubConnectionNamespaceDown)
}

func githubConnectionNamespaceUp(app core.App) error {
	connections, err := app.FindCollectionByNameOrId("github_connections")
	if err != nil {
		return err
	}
	if err := dedupeGitHubConnections(app); err != nil {
		return err
	}
	connections.RemoveIndex("idx_github_connections_namespace_user")
	connections.Fields.RemoveByName("user")
	if field, ok := connections.Fields.GetByName("account_id").(*core.TextField); ok {
		field.Required = true
	}
	connections.AddIndex("idx_github_connections_namespace_account", true, "namespace, account_id", "")
	return app.Save(connections)
}

// dedupeGitHubConnections keeps one usable row per namespace and account before the new
// unique index. A row without an account ID can never be matched to an installation again,
// and duplicates were possible while the unique index included the member.
func dedupeGitHubConnections(app core.App) error {
	rows, err := app.FindAllRecords("github_connections")
	if err != nil {
		return err
	}
	keep := make(map[string]*core.Record, len(rows))
	for _, row := range rows {
		account := row.GetString("account_id")
		if account == "" {
			if err := app.Delete(row); err != nil {
				return err
			}
			continue
		}
		key := row.GetString("namespace") + "\x00" + account
		current := keep[key]
		if current == nil || preferredGitHubConnection(row, current) {
			if current != nil {
				if err := app.Delete(current); err != nil {
					return err
				}
			}
			keep[key] = row
			continue
		}
		if err := app.Delete(row); err != nil {
			return err
		}
	}
	return nil
}

// preferredGitHubConnection prefers a live row, then the most recently updated one.
func preferredGitHubConnection(a, b *core.Record) bool {
	if aRevoked, bRevoked := !a.GetDateTime("revoked_at").IsZero(), !b.GetDateTime("revoked_at").IsZero(); aRevoked != bRevoked {
		return !aRevoked
	}
	return a.GetDateTime("updated").Time().After(b.GetDateTime("updated").Time())
}

func githubConnectionNamespaceDown(app core.App) error {
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	connections, err := app.FindCollectionByNameOrId("github_connections")
	if err != nil {
		return err
	}
	connections.RemoveIndex("idx_github_connections_namespace_account")
	connections.Fields.Add(&core.RelationField{Name: "user", CollectionId: users.Id, MaxSelect: 1})
	connections.AddIndex("idx_github_connections_namespace_user", false, "namespace, user", "")
	if field, ok := connections.Fields.GetByName("account_id").(*core.TextField); ok {
		field.Required = false
	}
	return app.Save(connections)
}
