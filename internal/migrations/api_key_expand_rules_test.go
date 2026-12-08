package migrations

import (
	"reflect"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestAPIKeyExpandRulesRollback(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	rules := func() map[string][2]*string {
		t.Helper()
		out := map[string][2]*string{}
		for _, target := range apiKeyExpandRules {
			c, err := app.FindCollectionByNameOrId(target.collection)
			if err != nil {
				t.Fatal(err)
			}
			out[target.collection] = [2]*string{c.ListRule, c.ViewRule}
		}
		return out
	}
	upgraded := rules()
	for name, r := range upgraded {
		if r[1] == nil {
			t.Fatalf("%s has no view rule for API keys", name)
		}
	}
	// User key clauses come later and roll back first.
	if err := app.RunInTransaction(func(tx core.App) error { return setUserKeyRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	if err := app.RunInTransaction(func(tx core.App) error { return setAPIKeyExpandRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"runtimes", "secrets"} {
		if rules()[name][1] != nil {
			t.Fatalf("%s kept a view rule after rollback", name)
		}
	}
	if err := app.RunInTransaction(func(tx core.App) error {
		if err := setAPIKeyExpandRules(tx, true); err != nil {
			return err
		}
		return setUserKeyRules(tx, true)
	}); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(upgraded, rules()) {
		t.Fatal("rollback and reapply changed rules")
	}
}
