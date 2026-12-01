package abcli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

func TestSelfUpdate(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the stand-in binaries are shell scripts")
	}
	name, err := releaseName()
	if err != nil {
		t.Skip(err)
	}
	script := func(version string) []byte { return []byte("#!/bin/sh\necho " + version + "\n") }
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	latest := script("v2")
	sums := sum(latest) + "  " + name + "\n" + strings.Repeat("0", 64) + "  abcli-other-platform\n"
	served := latest
	var downloads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cli/abcli/SHA256SUMS":
			w.Write([]byte(sums))
		case "/cli/abcli/" + name:
			downloads.Add(1)
			w.Write(served)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	base := server.URL + "/cli/abcli/"
	exe := filepath.Join(t.TempDir(), "abcli")
	if err := os.WriteFile(exe, script("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	update := func() (string, error) {
		var out bytes.Buffer
		err := selfUpdate(context.Background(), server.Client(), base, exe, &out)
		return out.String(), err
	}

	if out, err := update(); err != nil || out != "Updated abcli from v1 to v2.\n" {
		t.Fatalf("update: %q %v", out, err)
	}
	if got, _ := os.ReadFile(exe); !bytes.Equal(got, latest) {
		t.Fatal("the binary was not replaced")
	}
	if info, _ := os.Stat(exe); info.Mode().Perm()&0o111 == 0 {
		t.Fatal("the new binary is not executable")
	}
	if out, err := update(); err != nil || out != "abcli is up to date (v2).\n" {
		t.Fatalf("second update: %q %v", out, err)
	}

	// A download that never matches its checksum leaves the binary alone.
	if err := os.WriteFile(exe, script("v1"), 0o755); err != nil {
		t.Fatal(err)
	}
	served, downloads = []byte("tampered"), atomic.Int32{}
	if _, err := update(); err == nil || !strings.Contains(err.Error(), "did not match") || downloads.Load() != 2 {
		t.Fatalf("tampered update: %v after %d downloads", err, downloads.Load())
	}
	if got, _ := os.ReadFile(exe); !bytes.Equal(got, script("v1")) {
		t.Fatal("a failed update changed the binary")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(exe), ".abcli-update-*")); len(leftovers) != 0 {
		t.Fatalf("staged files left behind: %v", leftovers)
	}

	// A release without this platform is refused.
	sums = strings.Repeat("0", 64) + "  abcli-other-platform\n"
	if _, err := update(); err == nil || !strings.Contains(err.Error(), "has no "+name) {
		t.Fatalf("missing platform: %v", err)
	}
}

func TestReleaseBase(t *testing.T) {
	for origin, want := range map[string]string{
		"":                       "https://angelbase.ai.id/cli/abcli/",
		"https://example.test":   "https://example.test/cli/abcli/",
		"http://127.0.0.1:8090/": "http://127.0.0.1:8090/cli/abcli/",
	} {
		if got, err := releaseBase(origin); err != nil || got != want {
			t.Errorf("%q: got %q %v, want %q", origin, got, err, want)
		}
	}
	if _, err := releaseBase("http://example.test"); err == nil {
		t.Error("expected plain HTTP to be refused for a remote origin")
	}
}
