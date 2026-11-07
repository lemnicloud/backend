package platformkey

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestLocationIsBesideDataDir(t *testing.T) {
	if got, want := Location("/srv/data/pb"), "/srv/data/platform.key"; got != want {
		t.Fatalf("Location = %q, want %q", got, want)
	}
}

func TestEnsure(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pb")
	path := Location(dataDir)
	if err := Ensure(dataDir, true); err == nil {
		t.Fatal("created a key while data depends on the missing one")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("key file after refusal: %v", err)
	}
	if err := Ensure(dataDir, false); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 || info.Size() != keySize {
		t.Fatalf("mode %v, size %d", info.Mode().Perm(), info.Size())
	}
	first, _ := os.ReadFile(path)
	for _, inUse := range []bool{false, true} {
		if err := Ensure(dataDir, inUse); err != nil {
			t.Fatal(err)
		}
	}
	if again, _ := os.ReadFile(path); !bytes.Equal(first, again) {
		t.Fatal("an existing key was replaced")
	}
	if entries, _ := os.ReadDir(filepath.Dir(path)); len(entries) != 1 {
		t.Fatalf("left %d files behind", len(entries))
	}
	if err := os.WriteFile(path, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Ensure(dataDir, false); err == nil {
		t.Fatal("accepted a damaged key")
	}
	if damaged, _ := os.ReadFile(path); string(damaged) != "short" {
		t.Fatal("replaced a damaged key instead of reporting it")
	}
}

func TestLabelsDeriveSeparateKeys(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pb")
	if err := Ensure(dataDir, false); err != nil {
		t.Fatal(err)
	}
	certs, err := AEAD(dataDir, DomainCertificates)
	if err != nil {
		t.Fatal(err)
	}
	other, err := AEAD(dataDir, "angelcloud/other/v1")
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := Seal(certs, []byte("secret"), []byte("id"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(certs, sealed, []byte("id")); err != nil || string(got) != "secret" {
		t.Fatalf("opened %q, %v", got, err)
	}
	if _, err := Open(other, sealed, []byte("id")); err == nil {
		t.Fatal("opened under another label's key")
	}
	if _, err := Open(certs, sealed, []byte("other")); err == nil {
		t.Fatal("opened with other additional data")
	}
	root, _ := os.ReadFile(Location(dataDir))
	direct, _ := NewGCM(root)
	if _, err := Open(direct, sealed, []byte("id")); err == nil {
		t.Fatal("the root key opened a derived key's ciphertext")
	}
}

func TestAEADDoesNotCreateTheKey(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pb")
	if _, err := AEAD(dataDir, DomainCertificates); err == nil {
		t.Fatal("AEAD worked with no key file")
	}
	if _, err := os.Stat(Location(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("key file: %v", err)
	}
}
