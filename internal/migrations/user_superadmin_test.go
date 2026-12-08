package migrations

import (
	"reflect"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestSuperadminRulesRollback(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	rules := func() map[string][]*string {
		t.Helper()
		collections, err := app.FindAllCollections()
		if err != nil {
			t.Fatal(err)
		}
		out := map[string][]*string{}
		for _, c := range collections {
			out[c.Name] = []*string{c.ListRule, c.ViewRule, c.CreateRule, c.UpdateRule, c.DeleteRule}
		}
		return out
	}
	upgraded := rules()
	// Migrations roll back newest first: the API key clauses come off before this one.
	if err := app.RunInTransaction(func(tx core.App) error { return setUserKeyRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	if err := app.RunInTransaction(func(tx core.App) error { return setAPIKeyRules(tx, false) }); err != nil {
		t.Fatal(err)
	}
	if err := app.RunInTransaction(userSuperadminDown); err != nil {
		t.Fatal(err)
	}
	users, _ := app.FindCollectionByNameOrId("users")
	if users.Fields.GetByName("superadmin") != nil {
		t.Fatal("rollback kept flag")
	}
	original := rules()
	if reflect.DeepEqual(upgraded, original) {
		t.Fatal("no rules changed")
	}
	// Locked collections must not gain any API access from this migration.
	env, _ := app.FindCollectionByNameOrId("env_vars")
	if env.ListRule != nil || env.ViewRule != nil {
		t.Fatal("env records exposed")
	}
	if err := app.RunInTransaction(userSuperadminUp); err != nil {
		t.Fatal(err)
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
	users, _ = app.FindCollectionByNameOrId("users")
	if _, ok := users.Fields.GetByName("superadmin").(*core.BoolField); !ok {
		t.Fatal("missing boolean grant")
	}
}
