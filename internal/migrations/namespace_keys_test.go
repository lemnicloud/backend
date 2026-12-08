package migrations

import (
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/internal/platformkey"
)

// oldEnvSchema puts env_vars and namespaces back as they were before the migration.
func oldEnvSchema(t *testing.T, app core.App) {
	t.Helper()
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		t.Fatal(err)
	}
	namespaces.Fields.RemoveByName("encryption_key")
	if err := app.Save(namespaces); err != nil {
		t.Fatal(err)
	}
	env, err := app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		t.Fatal(err)
	}
	env.Fields.RemoveByName("ciphertext")
	env.Fields.Add(&core.TextField{Name: "value", Max: 65536}, &core.TextField{Name: "secret_value", Hidden: true, Max: 65536})
	if err := app.Save(env); err != nil {
		t.Fatal(err)
	}
}

func TestEncryptNamespaces(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	oldEnvSchema(t, app)
	insert := func(table string, row dbx.Params) {
		t.Helper()
		if _, err := app.DB().Insert(table, row).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{"namespaceaaaaaa", "namespacebbbbbb"} {
		insert("namespaces", dbx.Params{"id": id, "slug": id, "logs_account_id": 1000 + i})
	}
	insert("env_vars", dbx.Params{"id": "plainaaaaaaaaaa", "namespace": "namespaceaaaaaa", "service": "serviceaaaaaaaa", "key": "PLAIN", "value": "plain value"})
	insert("env_vars", dbx.Params{"id": "secretaaaaaaaaa", "namespace": "namespaceaaaaaa", "service": "serviceaaaaaaaa", "key": "TOKEN", "secret": true, "secret_value": "secret value"})
	insert("env_vars", dbx.Params{"id": "emptyaaaaaaaaaa", "namespace": "namespacebbbbbb", "service": "servicebbbbbbbb", "key": "EMPTY"})

	if err := app.RunInTransaction(encryptNamespaces); err != nil {
		t.Fatal(err)
	}

	wrapped := map[string]string{}
	for _, id := range []string{"namespaceaaaaaa", "namespacebbbbbb"} {
		var w string
		if err := app.DB().Select("encryption_key").From("namespaces").Where(dbx.HashExp{"id": id}).Row(&w); err != nil || w == "" {
			t.Fatalf("%s key %q, %v", id, w, err)
		}
		wrapped[id] = w
	}
	if wrapped["namespaceaaaaaa"] == wrapped["namespacebbbbbb"] {
		t.Fatal("two namespaces got one key")
	}
	for _, want := range []struct{ id, namespace, service, key, value string }{
		{"plainaaaaaaaaaa", "namespaceaaaaaa", "serviceaaaaaaaa", "PLAIN", "plain value"},
		{"secretaaaaaaaaa", "namespaceaaaaaa", "serviceaaaaaaaa", "TOKEN", "secret value"},
		{"emptyaaaaaaaaaa", "namespacebbbbbb", "servicebbbbbbbb", "EMPTY", ""},
	} {
		var sealed string
		if err := app.DB().Select("ciphertext").From("env_vars").Where(dbx.HashExp{"id": want.id}).Row(&sealed); err != nil {
			t.Fatal(err)
		}
		if want.value != "" && strings.Contains(sealed, want.value) {
			t.Fatalf("%s stored in the clear", want.key)
		}
		aead, err := platformkey.EnvCipher(app.DataDir(), want.namespace, wrapped[want.namespace])
		if err != nil {
			t.Fatal(err)
		}
		if got, err := platformkey.OpenEnv(aead, want.namespace, want.service, want.key, sealed); err != nil || got != want.value {
			t.Fatalf("%s = %q, %v", want.key, got, err)
		}
	}
	env, err := app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		t.Fatal(err)
	}
	if env.Fields.GetByName("value") != nil || env.Fields.GetByName("secret_value") != nil {
		t.Fatal("the plaintext columns are still there")
	}
	if env.ListRule != nil || env.ViewRule != nil {
		t.Fatal("env_vars is still readable through the records API")
	}
}
