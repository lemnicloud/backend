package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/internal/platformkey"
)

func TestCreateSecretsMovesStorageKeys(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	// Back to before: no secrets, and storage_keys as it was.
	services, _ := app.FindCollectionByNameOrId("services")
	services.Fields.RemoveByName("git_secret")
	if err := app.Save(services); err != nil {
		t.Fatal(err)
	}
	secrets, err := app.FindCollectionByNameOrId("secrets")
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(secrets); err != nil {
		t.Fatal(err)
	}
	namespaces, _ := app.FindCollectionByNameOrId("namespaces")
	keys := core.NewBaseCollection("storage_keys")
	keys.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, MaxSelect: 1},
		&core.TextField{Name: "name"}, &core.TextField{Name: "access_key_id"}, &core.TextField{Name: "secret_sealed", Hidden: true},
		&core.TextField{Name: "created_by"},
	)
	addTimestamps(keys)
	if err := app.Save(keys); err != nil {
		t.Fatal(err)
	}
	const ns = "namespaceaaaaaa"
	wrapped, err := platformkey.NewNamespaceKey(app.DataDir(), ns)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB().Insert("namespaces", dbx.Params{"id": ns, "slug": "a", "logs_account_id": 1000, "encryption_key": wrapped}).Execute(); err != nil {
		t.Fatal(err)
	}
	aead, _ := platformkey.DataCipher(app.DataDir(), ns, wrapped)
	for i, id := range []string{"keyaaaaaaaaaaaa", "keybbbbbbbbbbbb"} {
		sealed, _ := platformkey.SealField(aead, ns, "storage_keys", id, "secret", "s3cret-"+id)
		// Two keys with one name: the second gets a number.
		_, err := app.DB().Insert("storage_keys", dbx.Params{"id": id, "namespace": ns, "name": "Laptop", "access_key_id": "ac" + id[:3] + string(rune('0'+i)), "secret_sealed": sealed, "created": "2026-01-0" + string(rune('1'+i)) + " 00:00:00.000Z"}).Execute()
		if err != nil {
			t.Fatal(err)
		}
	}

	if err := app.RunInTransaction(createSecrets); err != nil {
		t.Fatal(err)
	}

	if _, err := app.FindCollectionByNameOrId("storage_keys"); err == nil {
		t.Fatal("storage_keys is still there")
	}
	var rows []struct {
		ID     string `db:"id"`
		Name   string `db:"name"`
		Kind   string `db:"kind"`
		Sealed string `db:"secret_sealed"`
	}
	if err := app.DB().Select("id", "name", "kind", "secret_sealed").From("secrets").OrderBy("created").All(&rows); err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Name != "Laptop" || rows[1].Name != "Laptop 2" {
		t.Fatalf("rows = %+v", rows)
	}
	for _, r := range rows {
		got, err := platformkey.OpenField(aead, ns, "secrets", r.ID, "secret", r.Sealed)
		if err != nil || got != "s3cret-"+r.ID || r.Kind != "s3" {
			t.Fatalf("%s = %q, %s, %v", r.ID, got, r.Kind, err)
		}
	}
}
