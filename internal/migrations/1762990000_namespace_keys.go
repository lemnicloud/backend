package migrations

import (
	"fmt"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"

	"angelcloud/backend/internal/platformkey"
)

// Every namespace gets its own key, wrapped with the platform key, and every environment
// variable is encrypted with a key derived from it. Values can't be filtered or returned by
// the records API any more, so env_vars becomes backend-only: GET /api/services/{id}/env
// reads them. Going back means restoring the database backup, as encrypting drops the
// plaintext columns.
func init() {
	m.Register(encryptNamespaces, nil)
}

func encryptNamespaces(app core.App) error {
	dataDir := app.DataDir()
	if err := platformkey.Ensure(dataDir, false); err != nil {
		return err
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.TextField{Name: "encryption_key", Hidden: true, Max: 1024})
	if err := app.Save(namespaces); err != nil {
		return err
	}
	env, err := app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		return err
	}
	// Base64 of a 64 KB value, its nonce and its tag.
	env.Fields.Add(&core.TextField{Name: "ciphertext", Hidden: true, Max: 128 << 10})
	if err := app.Save(env); err != nil {
		return err
	}

	var ids []string
	if err := app.DB().Select("id").From("namespaces").Column(&ids); err != nil {
		return err
	}
	wrappedKeys := make(map[string]string, len(ids))
	for _, id := range ids {
		wrapped, err := platformkey.NewNamespaceKey(dataDir, id)
		if err != nil {
			return err
		}
		wrappedKeys[id] = wrapped
		_, err = app.DB().Update("namespaces", dbx.Params{"encryption_key": wrapped}, dbx.HashExp{"id": id}).Execute()
		if err != nil {
			return err
		}
	}

	// Not record saves: the values don't change, so no hook, revision or release should run.
	var rows []struct {
		ID          string `db:"id"`
		Namespace   string `db:"namespace"`
		Service     string `db:"service"`
		Key         string `db:"key"`
		Value       string `db:"value"`
		SecretValue string `db:"secret_value"`
		Secret      bool   `db:"secret"`
	}
	err = app.DB().Select("id", "namespace", "service", "key", "value", "secret_value", "secret").From("env_vars").All(&rows)
	if err != nil {
		return err
	}
	for _, row := range rows {
		wrapped, ok := wrappedKeys[row.Namespace]
		if !ok {
			return fmt.Errorf("variable %s belongs to a missing namespace %q", row.ID, row.Namespace)
		}
		aead, err := platformkey.EnvCipher(dataDir, row.Namespace, wrapped)
		if err != nil {
			return err
		}
		value := row.Value
		if row.Secret {
			value = row.SecretValue
		}
		sealed, err := platformkey.SealEnv(aead, row.Namespace, row.Service, row.Key, value)
		if err != nil {
			return err
		}
		_, err = app.DB().Update("env_vars", dbx.Params{"ciphertext": sealed}, dbx.HashExp{"id": row.ID}).Execute()
		if err != nil {
			return err
		}
	}

	env, err = app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		return err
	}
	env.Fields.RemoveByName("value")
	env.Fields.RemoveByName("secret_value")
	env.ListRule = nil
	env.ViewRule = nil
	return app.Save(env)
}
