package migrations

import (
	"fmt"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"

	"angelcloud/backend/internal/platformkey"
)

// A namespace's secrets: Git credentials over HTTPS or SSH, and S3 keys. They replace
// storage_keys, whose rows become s3 secrets. The collection has no API rules: everything goes
// through /api/namespaces/{id}/secrets, which never returns a value.
func init() {
	m.Register(createSecrets, nil)
}

func createSecrets(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	secrets := core.NewBaseCollection("secrets")
	secrets.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.TextField{Name: "name", Required: true, Max: 64},
		&core.SelectField{Name: "kind", Required: true, MaxSelect: 1, Values: []string{"git_https", "git_ssh", "s3"}},
		// What stays visible.
		&core.TextField{Name: "username", Max: 255},
		&core.TextField{Name: "public_key", Max: 16384},
		&core.TextField{Name: "fingerprint", Max: 128},
		&core.TextField{Name: "access_key_id", Max: 32},
		// What's sealed with the namespace's key and never returned.
		&core.TextField{Name: "password_sealed", Hidden: true, Max: 16384},
		&core.TextField{Name: "private_key_sealed", Hidden: true, Max: 65536},
		&core.TextField{Name: "passphrase_sealed", Hidden: true, Max: 4096},
		&core.TextField{Name: "secret_sealed", Hidden: true, Max: 1024},
		&core.RelationField{Name: "created_by", CollectionId: users.Id, MaxSelect: 1},
	)
	addTimestamps(secrets)
	secrets.AddIndex("idx_secrets_namespace_name", true, "namespace, name COLLATE NOCASE", "")
	secrets.AddIndex("idx_secrets_access_key_id", true, "access_key_id", "access_key_id != ''")
	if err := app.Save(secrets); err != nil {
		return err
	}

	old, err := app.FindCollectionByNameOrId("storage_keys")
	if err != nil {
		return nil
	}
	var rows []struct {
		ID        string `db:"id"`
		Namespace string `db:"namespace"`
		Name      string `db:"name"`
		Access    string `db:"access_key_id"`
		Sealed    string `db:"secret_sealed"`
		CreatedBy string `db:"created_by"`
		Created   string `db:"created"`
		Updated   string `db:"updated"`
	}
	if err := app.DB().Select("id", "namespace", "name", "access_key_id", "secret_sealed", "created_by", "created", "updated").From("storage_keys").OrderBy("created").All(&rows); err != nil {
		return err
	}
	taken := map[string]bool{}
	for _, row := range rows {
		var wrapped string
		if err := app.DB().Select("encryption_key").From("namespaces").Where(dbx.HashExp{"id": row.Namespace}).Row(&wrapped); err != nil {
			return fmt.Errorf("storage key %s: namespace %q: %w", row.ID, row.Namespace, err)
		}
		aead, err := platformkey.DataCipher(app.DataDir(), row.Namespace, wrapped)
		if err != nil {
			return err
		}
		secret, err := platformkey.OpenField(aead, row.Namespace, "storage_keys", row.ID, "secret", row.Sealed)
		if err != nil {
			return fmt.Errorf("storage key %s: %w", row.ID, err)
		}
		sealed, err := platformkey.SealField(aead, row.Namespace, "secrets", row.ID, "secret", secret)
		if err != nil {
			return err
		}
		name := row.Name
		for n := 2; taken[row.Namespace+"/"+strings.ToLower(name)]; n++ {
			name = fmt.Sprintf("%s %d", row.Name, n)
		}
		taken[row.Namespace+"/"+strings.ToLower(name)] = true
		_, err = app.DB().Insert("secrets", dbx.Params{
			"id": row.ID, "namespace": row.Namespace, "name": name, "kind": "s3", "access_key_id": row.Access,
			"secret_sealed": sealed, "created_by": row.CreatedBy, "created": row.Created, "updated": row.Updated,
		}).Execute()
		if err != nil {
			return err
		}
	}
	return app.Delete(old)
}
