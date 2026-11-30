package migrations

import (
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// API keys become namespace credentials. The collection is an auth collection so a key can
// be a request's auth record and collection rules can name it. Nothing signs in to it:
// password, OTP, OAuth2 and MFA are off, and only superusers can read it through the
// records API. The platform authenticates keys itself.

const superadminClause = `(@request.auth.collectionName = "users" && @request.auth.superadmin = true)`

// apiKeyRuleCollections are the collections an API key can reach through the records API,
// with the field that holds a record's namespace.
var apiKeyRuleCollections = []struct{ name, field string }{
	{"namespaces", "id"},
	{"namespace_members", "namespace"},
	{"services", "namespace"},
	{"releases", "namespace"},
	{"deployments", "namespace"},
	{"networks", "namespace"},
	{"volumes", "namespace"},
	{"domains", "namespace"},
	{"service_routes", "namespace"},
}

func apiKeyClause(field, level string) string {
	clause := `@request.auth.collectionName = "api_keys" && @request.auth.namespace = ` + field
	switch level {
	case "write":
		clause += ` && @request.auth.level != "read"`
	case "delete":
		clause += ` && @request.auth.level = "delete"`
	}
	return "(" + clause + ")"
}

// withAPIKeyClause adds the key clause next to the superadmin clause, inside the group that
// grants access, so conditions after the group still apply to keys. A rule without that
// group gets the clause as an alternative to the whole rule.
func withAPIKeyClause(rule *string, field, level string) *string {
	if rule == nil {
		return nil
	}
	key := apiKeyClause(field, level)
	if strings.Contains(*rule, superadminClause) && !strings.HasPrefix(*rule, `@request.auth.collectionName = "users" && `) {
		return types.Pointer(strings.Replace(*rule, superadminClause, superadminClause+" || "+key, 1))
	}
	return types.Pointer("(" + *rule + ") || " + key)
}

func withoutAPIKeyClause(rule *string, field, level string) *string {
	if rule == nil {
		return nil
	}
	key := apiKeyClause(field, level)
	if strings.Contains(*rule, superadminClause+" || "+key) {
		return types.Pointer(strings.Replace(*rule, superadminClause+" || "+key, superadminClause, 1))
	}
	if inner, ok := strings.CutSuffix(*rule, ") || "+key); ok {
		return types.Pointer(strings.TrimPrefix(inner, "("))
	}
	return rule
}

func setAPIKeyRules(app core.App, add bool) error {
	change := withAPIKeyClause
	if !add {
		change = withoutAPIKeyClause
	}
	for _, target := range apiKeyRuleCollections {
		c, err := app.FindCollectionByNameOrId(target.name)
		if err != nil {
			return err
		}
		c.ListRule = change(c.ListRule, target.field, "read")
		c.ViewRule = change(c.ViewRule, target.field, "read")
		if target.name != "namespaces" {
			// A key never creates a namespace.
			c.CreateRule = change(c.CreateRule, target.field, "write")
		}
		c.UpdateRule = change(c.UpdateRule, target.field, "write")
		if target.name != "namespaces" {
			// A key never deletes a namespace.
			c.DeleteRule = change(c.DeleteRule, target.field, "delete")
		}
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	m.Register(func(app core.App) error {
		old, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		// No keys were issued under the user-owned model, so nothing is carried over.
		if err := app.Delete(old); err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		keys := core.NewAuthCollection("api_keys")
		keys.ListRule, keys.ViewRule, keys.CreateRule, keys.UpdateRule, keys.DeleteRule = nil, nil, nil, nil, nil
		keys.AuthRule, keys.ManageRule = nil, nil
		keys.PasswordAuth.Enabled = false
		keys.OAuth2.Enabled = false
		keys.OTP.Enabled = false
		keys.MFA.Enabled = false
		keys.Fields.Add(
			// Keys have no email. Defining the field first keeps it optional.
			&core.EmailField{Name: core.FieldNameEmail, System: true},
			&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.TextField{Name: "name", Required: true, Max: 64},
			&core.SelectField{Name: "level", Required: true, MaxSelect: 1, Values: []string{"read", "write", "delete"}},
			&core.TextField{Name: "token_hash", Required: true, Hidden: true, Min: 64, Max: 64},
			&core.TextField{Name: "suffix", Hidden: true, Pattern: "^[0-9a-f]{4}$", Max: 4},
			// Who created the key, for the record. It plays no part in access.
			&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
			&core.DateField{Name: "last_used_at"},
			&core.AutodateField{Name: "created", OnCreate: true},
			&core.AutodateField{Name: "updated", OnCreate: true, OnUpdate: true},
		)
		keys.AddIndex("idx_api_keys_namespace", false, "namespace, created", "")
		keys.AddIndex("idx_api_keys_token_hash", true, "token_hash", "")
		if err := app.Save(keys); err != nil {
			return err
		}
		// Webhooks and schedules act as whoever created them: a user, or now a key.
		for _, f := range []struct{ collection, field string }{{"webhooks", "created_by_key"}, {"scheduled_jobs", "run_as_key"}} {
			c, err := app.FindCollectionByNameOrId(f.collection)
			if err != nil {
				return err
			}
			c.Fields.Add(&core.RelationField{Name: f.field, CollectionId: keys.Id, MaxSelect: 1})
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return setAPIKeyRules(app, true)
	}, func(app core.App) error {
		if err := setAPIKeyRules(app, false); err != nil {
			return err
		}
		for _, f := range []struct{ collection, field string }{{"webhooks", "created_by_key"}, {"scheduled_jobs", "run_as_key"}} {
			c, err := app.FindCollectionByNameOrId(f.collection)
			if err != nil {
				return err
			}
			c.Fields.RemoveByName(f.field)
			if err := app.Save(c); err != nil {
				return err
			}
		}
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		if err := app.Delete(keys); err != nil {
			return err
		}
		users, err := app.FindCollectionByNameOrId("users")
		if err != nil {
			return err
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		// Restore the user-owned shape, empty, so earlier migrations can roll back.
		old := core.NewBaseCollection("api_keys")
		old.Fields.Add(
			&core.RelationField{Name: "owner", CollectionId: users.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.SelectField{Name: "permission", Required: true, MaxSelect: 1, Values: []string{"read", "deploy", "write", "delete"}},
			&core.TextField{Name: "name", Required: true, Max: 64},
			&core.TextField{Name: "token_hash", Required: true, Hidden: true, Min: 64, Max: 64},
			&core.TextField{Name: "suffix", Hidden: true, Pattern: "^[0-9a-f]{4}$", Max: 4},
		)
		old.Fields.Add(&core.AutodateField{Name: "created", OnCreate: true})
		old.AddIndex("idx_api_keys_owner", false, "owner, created", "")
		return app.Save(old)
	})
}
