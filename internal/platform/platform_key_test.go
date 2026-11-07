package platform

import (
	"os"
	"path/filepath"
	"testing"

	"angelcloud/backend/internal/platformkey"
)

func init() {
	platformkey.Location = func(dataDir string) string { return filepath.Join(dataDir, "platform.key") }
}

func TestServeRefusesMissingPlatformKey(t *testing.T) {
	app, _, d := domainFixture(t)
	path := platformkey.Location(app.DataDir())
	if err := checkPlatformKey(app); err != nil {
		t.Fatal(err)
	}
	// With nothing depending on it, a missing key is simply created.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := checkPlatformKey(app); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	uploadTestCertificate(t, app, d, []string{d.GetString("hostname")})
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := checkPlatformKey(app); err == nil {
		t.Fatal("started with stored certificate keys and no platform key")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a new key replaced the missing one: %v", err)
	}
}
