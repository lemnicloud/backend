package platformkey

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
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

func TestNamespaceKeys(t *testing.T) {
	dataDir := filepath.Join(t.TempDir(), "pb")
	if err := Ensure(dataDir, false); err != nil {
		t.Fatal(err)
	}
	a, err := NewNamespaceKey(dataDir, "nsa")
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewNamespaceKey(dataDir, "nsb")
	if err != nil {
		t.Fatal(err)
	}
	zfsA, err := ZFSKey(dataDir, "nsa", a)
	if err != nil || len(zfsA) != keySize {
		t.Fatalf("zfs key: %d bytes, %v", len(zfsA), err)
	}
	if again, _ := ZFSKey(dataDir, "nsa", a); !bytes.Equal(zfsA, again) {
		t.Fatal("the ZFS key isn't stable")
	}
	if zfsB, _ := ZFSKey(dataDir, "nsb", b); bytes.Equal(zfsA, zfsB) {
		t.Fatal("two namespaces share a ZFS key")
	}
	if _, err := ZFSKey(dataDir, "nsb", a); err == nil {
		t.Fatal("a wrapped key opened under another namespace")
	}
	envA, err := EnvCipher(dataDir, "nsa", a)
	if err != nil {
		t.Fatal(err)
	}
	envB, _ := EnvCipher(dataDir, "nsb", b)
	sealed, err := SealEnv(envA, "nsa", "svc", "KEY", "value")
	if err != nil || !strings.HasPrefix(sealed, "v1:") {
		t.Fatalf("sealed %q, %v", sealed, err)
	}
	if got, err := OpenEnv(envA, "nsa", "svc", "KEY", sealed); err != nil || got != "value" {
		t.Fatalf("opened %q, %v", got, err)
	}
	for name, open := range map[string]func() (string, error){
		"another variable":  func() (string, error) { return OpenEnv(envA, "nsa", "svc", "OTHER", sealed) },
		"another service":   func() (string, error) { return OpenEnv(envA, "nsa", "other", "KEY", sealed) },
		"another namespace": func() (string, error) { return OpenEnv(envB, "nsa", "svc", "KEY", sealed) },
		"no prefix":         func() (string, error) { return OpenEnv(envA, "nsa", "svc", "KEY", sealed[3:]) },
	} {
		if _, err := open(); err == nil {
			t.Errorf("opened under %s", name)
		}
	}
	// The ZFS key must not open environment values: each use has its own key.
	direct, _ := NewGCM(zfsA)
	if _, err := OpenEnv(direct, "nsa", "svc", "KEY", sealed); err == nil {
		t.Fatal("the ZFS key opened an environment value")
	}
}
