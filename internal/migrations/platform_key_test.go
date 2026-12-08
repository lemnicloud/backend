package migrations

import (
	"crypto/rand"
	"os"
	"path/filepath"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"

	"angelcloud/backend/internal/platformkey"
)

func init() {
	platformkey.Location = func(dataDir string) string { return filepath.Join(dataDir, "platform.key") }
}

// oldCertificateKeys writes a domain-certificate.key and stores values sealed with it.
func oldCertificateKeys(t *testing.T, app core.App, keys map[string]string) (old []byte) {
	t.Helper()
	old = make([]byte, 32)
	rand.Read(old)
	if err := os.WriteFile(filepath.Join(app.DataDir(), "domain-certificate.key"), old, 0o600); err != nil {
		t.Fatal(err)
	}
	aead, err := platformkey.NewGCM(old)
	if err != nil {
		t.Fatal(err)
	}
	for id, key := range keys {
		sealed, err := platformkey.Seal(aead, []byte(key), []byte(id))
		if err != nil {
			t.Fatal(err)
		}
		insertDomain(t, app, id, sealed)
	}
	return old
}

func insertDomain(t *testing.T, app core.App, id, sealed string) {
	t.Helper()
	_, err := app.DB().Insert("domains", dbx.Params{"id": id, "hostname": id + ".example.com", "certificate_key_encrypted": sealed}).Execute()
	if err != nil {
		t.Fatal(err)
	}
}

func storedCertificateKey(t *testing.T, app core.App, id string) string {
	t.Helper()
	var sealed string
	if err := app.DB().Select("certificate_key_encrypted").From("domains").Where(dbx.HashExp{"id": id}).Row(&sealed); err != nil {
		t.Fatal(err)
	}
	return sealed
}

func TestMoveCertificateKeys(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	old := oldCertificateKeys(t, app, map[string]string{"domainaaaaaaaaa": "key a", "domainbbbbbbbbb": "key b"})
	insertDomain(t, app, "domainccccccccc", "")
	if err := app.RunInTransaction(moveCertificateKeys); err != nil {
		t.Fatal(err)
	}
	to, err := platformkey.AEAD(app.DataDir(), platformkey.DomainCertificates)
	if err != nil {
		t.Fatal(err)
	}
	from, _ := platformkey.NewGCM(old)
	for id, want := range map[string]string{"domainaaaaaaaaa": "key a", "domainbbbbbbbbb": "key b"} {
		sealed := storedCertificateKey(t, app, id)
		if got, err := platformkey.Open(to, sealed, []byte(id)); err != nil || string(got) != want {
			t.Fatalf("%s: opened %q, %v", id, got, err)
		}
		if _, err := platformkey.Open(from, sealed, []byte(id)); err == nil {
			t.Fatalf("%s still opens with the old key", id)
		}
	}
	if sealed := storedCertificateKey(t, app, "domainccccccccc"); sealed != "" {
		t.Fatalf("a domain with no certificate got %q", sealed)
	}
	// Kept for a rollback.
	if _, err := os.Stat(filepath.Join(app.DataDir(), "domain-certificate.key")); err != nil {
		t.Fatal(err)
	}
}

func TestMoveCertificateKeysKeepsValuesOnFailure(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	oldCertificateKeys(t, app, map[string]string{"domainaaaaaaaaa": "key a"})
	insertDomain(t, app, "domainzzzzzzzzz", "bm90IGEgcmVhbCBjaXBoZXJ0ZXh0IGF0IGFsbA==")
	before := storedCertificateKey(t, app, "domainaaaaaaaaa")
	if err := app.RunInTransaction(moveCertificateKeys); err == nil {
		t.Fatal("moved keys past an unreadable value")
	}
	if after := storedCertificateKey(t, app, "domainaaaaaaaaa"); after != before {
		t.Fatal("a failed move changed a stored value")
	}
}

func TestMoveCertificateKeysNeedsTheOldKey(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	insertDomain(t, app, "domainaaaaaaaaa", "c2VhbGVk")
	if err := app.RunInTransaction(moveCertificateKeys); err == nil {
		t.Fatal("moved keys with no domain-certificate.key")
	}
	if got := storedCertificateKey(t, app, "domainaaaaaaaaa"); got != "c2VhbGVk" {
		t.Fatalf("stored value = %q", got)
	}
}
