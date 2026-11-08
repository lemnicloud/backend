package migrations

import (
	"fmt"
	"os"
	"path/filepath"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"

	"angelcloud/backend/internal/platformkey"
)

// Uploaded certificates' private keys move from domain-certificate.key to a key derived
// from the platform key. Any value that can't be read stops the migration, and the
// transaction leaves every value as it was. domain-certificate.key stays on disk for a
// rollback: an operator deletes it. Going back means restoring the database backup.
func init() {
	m.Register(moveCertificateKeys, nil)
}

func moveCertificateKeys(app core.App) error {
	dataDir := app.DataDir()
	if err := platformkey.Ensure(dataDir, false); err != nil {
		return err
	}
	var rows []struct {
		ID     string `db:"id"`
		Sealed string `db:"certificate_key_encrypted"`
	}
	err := app.DB().Select("id", "certificate_key_encrypted").From("domains").
		Where(dbx.NewExp("certificate_key_encrypted != ''")).All(&rows)
	if err != nil || len(rows) == 0 {
		return err
	}
	oldKey, err := os.ReadFile(filepath.Join(dataDir, "domain-certificate.key"))
	if err != nil {
		return fmt.Errorf("reading the key of %d stored certificates: %w", len(rows), err)
	}
	from, err := platformkey.NewGCM(oldKey)
	if err != nil {
		return fmt.Errorf("domain-certificate.key: %w", err)
	}
	to, err := platformkey.AEAD(dataDir, platformkey.DomainCertificates)
	if err != nil {
		return err
	}
	for _, row := range rows {
		key, err := platformkey.Open(from, row.Sealed, []byte(row.ID))
		if err != nil {
			return fmt.Errorf("decrypting the certificate key of domain %s: %w", row.ID, err)
		}
		sealed, err := platformkey.Seal(to, key, []byte(row.ID))
		if err != nil {
			return err
		}
		// Not a record save: the certificate is unchanged, so no hook or revision should run.
		_, err = app.DB().Update("domains", dbx.Params{"certificate_key_encrypted": sealed}, dbx.HashExp{"id": row.ID}).Execute()
		if err != nil {
			return err
		}
	}
	return nil
}
