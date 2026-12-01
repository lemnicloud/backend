package migrations

import (
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// User API keys belong to a user instead of a namespace. A user key reaches every namespace
// the user is a member of, or a chosen set of them, and acts with the lower of its level and
// the user's current role. It never carries superadmin access. Namespace keys are unchanged.

// namespaceKeyClause matches the clause 1763630000 added for namespace keys, capturing the
// namespace field and the level condition.
var namespaceKeyClause = regexp.MustCompile(`\(@request\.auth\.collectionName = "api_keys" && @request\.auth\.namespace = ([a-z_]+)((?: && @request\.auth\.level (?:!=|=) "[a-z]+")?)\)`)

// memberRole matches the user part of a rule, such as namespace.writers.id ?= @request.auth.id.
var memberRole = regexp.MustCompile(`([a-z_.]*(?:readers|writers|admins))\.id \?= @request\.auth\.id`)

func userKeyClause(field, role, level string) string {
	return `(@request.auth.collectionName = "api_keys" && @request.auth.user != "" && ` +
		`(@request.auth.all_namespaces = true || @request.auth.namespaces.id ?= ` + field + `) && ` +
		role + `.id ?= @request.auth.user` + level + `)`
}

// withUserKeyClause adds a user key clause after each namespace key clause, requiring the
// membership role the rule asks of users.
func withUserKeyClause(rule *string) *string {
	if rule == nil {
		return nil
	}
	role := memberRole.FindStringSubmatch(*rule)
	if role == nil {
		return rule
	}
	return types.Pointer(namespaceKeyClause.ReplaceAllStringFunc(*rule, func(clause string) string {
		parts := namespaceKeyClause.FindStringSubmatch(clause)
		return clause + " || " + userKeyClause(parts[1], role[1], parts[2])
	}))
}

var userKeyClausePattern = regexp.MustCompile(` \|\| \(@request\.auth\.collectionName = "api_keys" && @request\.auth\.user != "" && [^()]*\([^()]*\)[^()]*\)`)

func withoutUserKeyClause(rule *string) *string {
	if rule == nil || !strings.Contains(*rule, "@request.auth.user != ") {
		return rule
	}
	return types.Pointer(userKeyClausePattern.ReplaceAllString(*rule, ""))
}

// secretsKeyView is the view rule 1763640000 gave secrets so keys can expand a service's Git
// secret. It names no role, so a user key needs the user to read the namespace.
const secretsKeyView = `@request.auth.collectionName = "api_keys" && @request.auth.namespace = namespace`

var secretsUserKeyView = "(" + secretsKeyView + ") || " + userKeyClause("namespace", "namespace.readers", "")

func setUserKeyRules(app core.App, add bool) error {
	change := withUserKeyClause
	if !add {
		change = withoutUserKeyClause
	}
	secrets, err := app.FindCollectionByNameOrId("secrets")
	if err != nil {
		return err
	}
	switch {
	case add && secrets.ViewRule != nil && *secrets.ViewRule == secretsKeyView:
		secrets.ViewRule = types.Pointer(secretsUserKeyView)
	case !add && secrets.ViewRule != nil && *secrets.ViewRule == secretsUserKeyView:
		secrets.ViewRule = types.Pointer(secretsKeyView)
	}
	if err := app.Save(secrets); err != nil {
		return err
	}
	for _, target := range apiKeyRuleCollections {
		c, err := app.FindCollectionByNameOrId(target.name)
		if err != nil {
			return err
		}
		c.ListRule = change(c.ListRule)
		c.ViewRule = change(c.ViewRule)
		c.CreateRule = change(c.CreateRule)
		c.UpdateRule = change(c.UpdateRule)
		c.DeleteRule = change(c.DeleteRule)
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}

func init() {
	m.Register(func(app core.App) error {
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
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
		// A namespace key has a namespace. A user key has a user instead.
		if f, ok := keys.Fields.GetByName("namespace").(*core.RelationField); ok {
			f.Required = false
		}
		keys.Fields.Add(
			&core.RelationField{Name: "user", CollectionId: users.Id, MaxSelect: 1, CascadeDelete: true},
			// all_namespaces includes namespaces the user joins later.
			&core.BoolField{Name: "all_namespaces"},
			// Deleting a namespace removes it from the list. The key stays.
			&core.RelationField{Name: "namespaces", CollectionId: namespaces.Id, MaxSelect: 1000},
		)
		keys.AddIndex("idx_api_keys_user", false, "user, created", "")
		if err := app.Save(keys); err != nil {
			return err
		}
		return setUserKeyRules(app, true)
	}, func(app core.App) error {
		if err := setUserKeyRules(app, false); err != nil {
			return err
		}
		keys, err := app.FindCollectionByNameOrId("api_keys")
		if err != nil {
			return err
		}
		if _, err := app.DB().NewQuery("DELETE FROM api_keys WHERE user != ''").Execute(); err != nil {
			return err
		}
		keys.RemoveIndex("idx_api_keys_user")
		for _, name := range []string{"user", "all_namespaces", "namespaces"} {
			keys.Fields.RemoveByName(name)
		}
		if f, ok := keys.Fields.GetByName("namespace").(*core.RelationField); ok {
			f.Required = true
		}
		return app.Save(keys)
	})
}
