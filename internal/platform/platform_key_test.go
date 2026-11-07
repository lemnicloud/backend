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
	// The fixture's namespace has a key wrapped with this file.
	app, _, _ := domainFixture(t)
	path := platformkey.Location(app.DataDir())
	if err := checkPlatformKey(app); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := checkPlatformKey(app); err == nil {
		t.Fatal("started with wrapped keys and no platform key")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a new key replaced the missing one: %v", err)
	}
}
