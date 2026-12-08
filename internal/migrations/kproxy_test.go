package migrations

import (
	"angelcloud/backend/internal/platformkey"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"strings"
	"testing"
)

func TestNamespaceCertificateMigration(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	wrapped, err := platformkey.NewNamespaceKey(app.DataDir(), "namespaceaaaaaa")
	if err != nil {
		t.Fatal(err)
	}
	for table, row := range map[string]dbx.Params{"namespaces": {"id": "namespaceaaaaaa", "slug": "certs", "logs_account_id": 12, "encryption_key": wrapped}, "services": {"id": "serviceaaaaaaaa", "namespace": "namespaceaaaaaa", "name": "app", "type": "web"}} {
		if _, err = app.DB().Insert(table, row).Execute(); err != nil {
			t.Fatal(err)
		}
	}
	aead, err := platformkey.AEAD(app.DataDir(), platformkey.DomainCertificates)
	if err != nil {
		t.Fatal(err)
	}
	old, err := platformkey.Seal(aead, []byte("PRIVATE_KEY"), []byte("domainaaaaaaaaa"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = app.DB().Insert("domains", dbx.Params{"id": "domainaaaaaaaaa", "service": "serviceaaaaaaaa", "namespace": "namespaceaaaaaa", "hostname": "app.example.com", "status": "pending", "certificate_pem": "CERTIFICATE", "certificate_key_encrypted": old}).Execute()
	if err != nil {
		t.Fatal(err)
	}
	if err = app.RunInTransaction(migrateNamespaceCertificates); err != nil {
		t.Fatal(err)
	}
	d, _ := app.FindRecordById("domains", "domainaaaaaaaaa")
	to, _ := platformkey.CertificateCipher(app.DataDir(), "namespaceaaaaaa", wrapped)
	for field, want := range map[string]string{"certificate_pem": "CERTIFICATE", "certificate_key_encrypted": "PRIVATE_KEY"} {
		stored := d.GetString(field)
		if !strings.HasPrefix(stored, "ns1:") || strings.Contains(stored, want) {
			t.Fatal("unencrypted migrated field")
		}
		out, err := platformkey.OpenField(to, "namespaceaaaaaa", "domains", d.Id, field, strings.TrimPrefix(stored, "ns1:"))
		if err != nil || out != want {
			t.Fatal("migration unreadable", err)
		}
	}
	before := d.GetString("certificate_key_encrypted")
	if err = app.RunInTransaction(migrateNamespaceCertificates); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if d.GetString("certificate_key_encrypted") != before {
		t.Fatal("migration not idempotent")
	}
	// A failed migration must not leave earlier records partly migrated.
	_, err = app.DB().Update("domains", dbx.Params{"certificate_key_encrypted": old, "certificate_pem": "CERTIFICATE"}, dbx.HashExp{"id": d.Id}).Execute()
	if err != nil {
		t.Fatal(err)
	}
	_, err = app.DB().Insert("domains", dbx.Params{"id": "domainbbbbbbbbb", "service": "serviceaaaaaaaa", "namespace": "namespaceaaaaaa", "hostname": "bad.example.com", "status": "pending", "certificate_key_encrypted": "corrupt"}).Execute()
	if err != nil {
		t.Fatal(err)
	}
	if err = app.RunInTransaction(func(tx core.App) error { return migrateNamespaceCertificates(tx) }); err == nil {
		t.Fatal("accepted unreadable key")
	}
	d, _ = app.FindRecordById("domains", d.Id)
	if d.GetString("certificate_key_encrypted") != old {
		t.Fatal("failed migration partially committed")
	}
}
