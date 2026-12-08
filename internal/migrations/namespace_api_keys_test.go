package migrations

import (
	"reflect"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestAPIKeyRulesRollback(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	rules := func() map[string][]string {
		t.Helper()
		out := map[string][]string{}
		for _, target := range apiKeyRuleCollections {
			c, err := app.FindCollectionByNameOrId(target.name)
			if err != nil {
				t.Fatal(err)
			}
			for _, rule := range []*string{c.ListRule, c.ViewRule, c.CreateRule, c.UpdateRule, c.DeleteRule} {
				if rule == nil {
					out[target.name] = append(out[target.name], "<nil>")
				} else {
					out[target.name] = append(out[target.name], *rule)
				}
			}
		}
		return out
	}
	upgraded := rules()
	// Roll back in migration order: user key clauses first, then namespace key clauses.
	if err := app.RunInTransaction(func(tx core.App) error { return setUserKeyRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(rules(), withoutUserKeys(upgraded)) {
		t.Fatal("user key rollback changed more than its clauses")
	}
	if err := app.RunInTransaction(func(tx core.App) error { return setAPIKeyRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	for name, list := range rules() {
		for _, rule := range list {
			if strings.Contains(rule, "api_keys") {
				t.Fatalf("%s kept an API key clause: %s", name, rule)
			}
		}
	}
	if err := app.RunInTransaction(func(tx core.App) error {
		if err := setAPIKeyRules(tx, true); err != nil {
			return err
		}
		return setUserKeyRules(tx, true)
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(upgraded, rules()) {
		t.Fatal("rollback and reapply changed rules")
	}
	namespaces, _ := app.FindCollectionByNameOrId("namespaces")
	if strings.Contains(*namespaces.CreateRule, "api_keys") || strings.Contains(*namespaces.DeleteRule, "api_keys") {
		t.Fatal("a key must never create or delete a namespace")
	}
}

func withoutUserKeys(rules map[string][]string) map[string][]string {
	out := map[string][]string{}
	for name, list := range rules {
		for _, rule := range list {
			out[name] = append(out[name], *withoutUserKeyClause(&rule))
		}
	}
	return out
}

// Every rule that admits a namespace key admits a user key in the same way, requiring the
// membership role the rule asks of users.
func TestUserAPIKeyRules(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	for _, name := range []string{"namespaces", "namespace_members", "services", "domains", "secrets"} {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, rule := range []*string{c.ListRule, c.ViewRule, c.CreateRule, c.UpdateRule, c.DeleteRule} {
			if rule == nil || !strings.Contains(*rule, `@request.auth.namespace = `) {
				continue
			}
			if strings.Count(*rule, `@request.auth.user != ""`) != strings.Count(*rule, `@request.auth.namespace = `) {
				t.Errorf("%s: user key clause missing: %s", name, *rule)
			}
			if !strings.Contains(*rule, `.id ?= @request.auth.user`) {
				t.Errorf("%s: user key clause has no membership check: %s", name, *rule)
			}
		}
	}
	members, _ := app.FindCollectionByNameOrId("namespace_members")
	if !strings.Contains(*members.UpdateRule, `namespace.admins.id ?= @request.auth.user && @request.auth.level != "read"`) {
		t.Fatalf("member changes must need an admin: %s", *members.UpdateRule)
	}
	services, _ := app.FindCollectionByNameOrId("services")
	if !strings.Contains(*services.DeleteRule, `namespace.writers.id ?= @request.auth.user && @request.auth.level = "delete"`) {
		t.Fatalf("service deletes must need a writer at Delete: %s", *services.DeleteRule)
	}
}
