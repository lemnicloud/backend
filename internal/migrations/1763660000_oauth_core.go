package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		text := func(name string, max int, hidden bool) *core.TextField {
			return &core.TextField{Name: name, Max: max, Hidden: hidden}
		}
		relation := func(name string, target *core.Collection, required bool) *core.RelationField {
			return &core.RelationField{Name: name, CollectionId: target.Id, MaxSelect: 1, Required: required, CascadeDelete: true}
		}
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		clients := core.NewBaseCollection("oauth_clients")
		clients.Fields.Add(
			&core.TextField{Name: "name", Max: 100, Required: true},
			&core.TextField{Name: "client_id", Max: 512, Required: true},
			&core.SelectField{Name: "preset", MaxSelect: 1, Required: true, Values: []string{"web", "spa", "native", "mcp"}},
			text("client_secret", 512, false), text("client_secret_sealed", 1024, true),
			&core.TextField{Name: "redirect_uris", Required: true, Max: 8192},
			&core.SelectField{Name: "scopes", MaxSelect: 6, Values: []string{"openid", "profile", "email", "namespaces:read", "namespaces:write", "namespaces:delete"}},
			&core.SelectField{Name: "resources", MaxSelect: 2, Values: []string{"api", "mcp"}},
			&core.SelectField{Name: "source", MaxSelect: 1, Values: []string{"admin", "cimd", "seed"}},
			&core.BoolField{Name: "first_party"}, &core.BoolField{Name: "disabled"},
		)
		clients.AddIndex("idx_oauth_clients_client_id", true, "client_id", "")
		if err := app.Save(clients); err != nil {
			return err
		}
		cli := core.NewRecord(clients)
		cli.Set("name", "abcli")
		cli.Set("client_id", "abcli")
		cli.Set("preset", "native")
		cli.Set("source", "seed")
		cli.Set("first_party", true)
		cli.Set("redirect_uris", "http://127.0.0.1/oauth/callback")
		cli.Set("scopes", []string{"namespaces:read", "namespaces:write", "namespaces:delete"})
		cli.Set("resources", []string{"api"})
		if err := app.Save(cli); err != nil {
			return err
		}

		keys.Fields.Add(relation("oauth_client", clients, false))
		if err := app.Save(keys); err != nil {
			return err
		}
		connections := core.NewBaseCollection("oauth_connections")
		connections.Fields.Add(relation("user", users, true), relation("client", clients, true), relation("key", keys, false),
			&core.JSONField{Name: "scopes", MaxSize: 4096}, &core.JSONField{Name: "resources", MaxSize: 4096},
			&core.BoolField{Name: "revoked"})
		connections.AddIndex("idx_oauth_connections_account_client", true, "user, client", "")
		if err := app.Save(connections); err != nil {
			return err
		}

		sessions := core.NewBaseCollection("oauth_sessions")
		sessions.Fields.Add(relation("connection", connections, true), &core.BoolField{Name: "revoked"},
			&core.AutodateField{Name: "created", OnCreate: true}, &core.DateField{Name: "last_used_at"}, &core.JSONField{Name: "constraints", MaxSize: 8192, Hidden: true})
		if err := app.Save(sessions); err != nil {
			return err
		}

		requests := core.NewBaseCollection("oauth_requests")
		requests.Fields.Add(relation("client", clients, true), text("handle", 64, true), text("binding", 64, true),
			text("redirect_uri", 2048, true), text("challenge", 43, true), text("state", 1024, true), text("nonce", 1024, true), text("prompt", 32, true), text("max_age", 20, true), &core.DateField{Name: "auth_time"},
			&core.JSONField{Name: "scopes", MaxSize: 4096, Hidden: true}, &core.JSONField{Name: "resources", MaxSize: 4096, Hidden: true},
			&core.DateField{Name: "expires"}, &core.BoolField{Name: "decided"},
			text("code", 64, true), &core.DateField{Name: "code_expires"}, &core.BoolField{Name: "redeemed"},
			relation("session", sessions, false))
		requests.AddIndex("idx_oauth_requests_handle", true, "handle", "")
		requests.AddIndex("idx_oauth_requests_code", true, "code", "code != ''")
		if err := app.Save(requests); err != nil {
			return err
		}

		tokens := core.NewBaseCollection("oauth_tokens")
		tokens.Fields.Add(relation("session", sessions, true), text("digest", 64, true),
			&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"access", "refresh"}},
			&core.DateField{Name: "expires"}, &core.BoolField{Name: "spent"},
			&core.JSONField{Name: "scopes", MaxSize: 4096, Hidden: true}, &core.JSONField{Name: "resources", MaxSize: 4096, Hidden: true})
		tokens.AddIndex("idx_oauth_tokens_digest", true, "digest", "")
		if err := app.Save(tokens); err != nil {
			return err
		}
		subjects := core.NewBaseCollection("oauth_subjects")
		subjects.Fields.Add(relation("user", users, true), text("subject", 64, false))
		subjects.AddIndex("idx_oauth_subjects_user", true, "user", "")
		subjects.AddIndex("idx_oauth_subjects_value", true, "subject", "")
		if err := app.Save(subjects); err != nil {
			return err
		}
		signing := core.NewBaseCollection("oauth_signing_keys")
		signing.Fields.Add(text("kid", 64, false), text("sealed", 4096, true),
			&core.BoolField{Name: "active"}, &core.AutodateField{Name: "created", OnCreate: true})
		signing.AddIndex("idx_oauth_signing_keys_kid", true, "kid", "")
		return app.Save(signing)
	}, func(app core.App) error {
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		keys.Fields.RemoveByName("oauth_client")
		if err := app.Save(keys); err != nil {
			return err
		}
		for _, name := range []string{"oauth_signing_keys", "oauth_subjects", "oauth_tokens", "oauth_requests", "oauth_sessions", "oauth_connections", "oauth_clients"} {
			collection, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(collection); err != nil {
				return err
			}
		}
		return nil
	})
}
