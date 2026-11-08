package migrations

import (
	"fmt"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"

	"angelcloud/backend/internal/platformkey"
)

// S3 secret keys, repository URLs and editor source code are encrypted with their namespace's
// key, in new hidden columns. The plaintext columns go. Going back means restoring the database
// backup.
func init() {
	m.Register(sealFieldsUp, nil)
}

func sealFieldsUp(app core.App) error {
	for _, table := range []struct {
		name   string
		fields []string
		sizes  []int
	}{
		// Sizes fit base64 of the largest value, with its nonce and tag.
		{"services", []string{"repo_url", "source_code"}, []int{4096, 700000}},
		{"releases", []string{"source_code"}, []int{700000}},
		{"storage_keys", []string{"secret"}, []int{1024}},
	} {
		collection, err := app.FindCollectionByNameOrId(table.name)
		if err != nil {
			// storage_keys is gone once secrets replace it.
			continue
		}
		for i, field := range table.fields {
			collection.Fields.Add(&core.TextField{Name: field + "_sealed", Hidden: true, Max: table.sizes[i]})
		}
		if err := app.Save(collection); err != nil {
			return err
		}
		for _, field := range table.fields {
			if err := sealColumn(app, table.name, field); err != nil {
				return err
			}
		}
		collection, err = app.FindCollectionByNameOrId(table.name)
		if err != nil {
			return err
		}
		for _, field := range table.fields {
			collection.Fields.RemoveByName(field)
		}
		if err := app.Save(collection); err != nil {
			return err
		}
	}
	return nil
}

func sealColumn(app core.App, table, field string) error {
	var rows []struct {
		ID        string `db:"id"`
		Namespace string `db:"namespace"`
		Value     string `db:"value"`
	}
	err := app.DB().Select("id", "namespace", field+" AS value").From(table).All(&rows)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.Value == "" {
			continue
		}
		var wrapped string
		err := app.DB().Select("encryption_key").From("namespaces").Where(dbx.HashExp{"id": row.Namespace}).Row(&wrapped)
		if err != nil {
			return fmt.Errorf("%s %s belongs to a missing namespace %q: %w", table, row.ID, row.Namespace, err)
		}
		aead, err := platformkey.DataCipher(app.DataDir(), row.Namespace, wrapped)
		if err != nil {
			return err
		}
		sealed, err := platformkey.SealField(aead, row.Namespace, table, row.ID, field, row.Value)
		if err != nil {
			return err
		}
		// Not a record save: the values don't change, so no hook, revision or release should run.
		_, err = app.DB().Update(table, dbx.Params{field + "_sealed": sealed}, dbx.HashExp{"id": row.ID}).Execute()
		if err != nil {
			return err
		}
	}
	return nil
}
