package migrations

import (
	"reflect"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestAPIKeyRulesRollback(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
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
	if err := app.RunInTransaction(func(tx core.App) error { return setAPIKeyRules(tx, true) }); err != nil {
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
