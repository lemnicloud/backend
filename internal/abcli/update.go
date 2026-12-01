package abcli

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// The latest release is published flat under /cli/abcli/ with SHA256SUMS beside it; see
// deploy/cli. update replaces the running binary the way install.sh installs it.

const maxBinary = 200 << 20

func updateCommand(origin string) *cobra.Command {
	return &cobra.Command{
		Use:     "update",
		Short:   "Update abcli to the latest release",
		Long:    "Download the latest abcli for this platform, verify its SHA-256 checksum, and replace this binary.",
		GroupID: "cli",
		Args:    terminalArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			base, err := releaseBase(origin)
			if err != nil {
				return usage("%s", err)
			}
			exe, err := os.Executable()
			if err == nil {
				exe, err = filepath.EvalSymlinks(exe)
			}
			if err != nil {
				return errors.New("could not find the abcli binary to update")
			}
			client := &http.Client{Timeout: 5 * time.Minute, CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				if req.URL.Scheme != "https" {
					return errors.New("refusing a non-HTTPS redirect")
				}
				return nil
			}}
			return selfUpdate(cmd.Context(), client, base, exe, cmd.OutOrStdout())
		},
	}
}

// releaseBase is where releases are published for the configured origin.
func releaseBase(origin string) (string, error) {
	client, err := NewClient(origin, "", "", nil)
	if err != nil {
		return "", err
	}
	return client.origin.Scheme + "://" + client.origin.Host + "/cli/abcli/", nil
}

// releaseName is this platform's binary in a release.
func releaseName() (string, error) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "darwin/amd64", "darwin/arm64", "linux/amd64", "linux/arm64", "freebsd/amd64", "freebsd/arm64":
		return "abcli-" + runtime.GOOS + "-" + runtime.GOARCH, nil
	case "windows/amd64", "windows/arm64":
		return "abcli-" + runtime.GOOS + "-" + runtime.GOARCH + ".exe", nil
	}
	return "", fmt.Errorf("no abcli release is published for %s/%s", runtime.GOOS, runtime.GOARCH)
}

func selfUpdate(ctx context.Context, client *http.Client, base, exe string, out io.Writer) error {
	name, err := releaseName()
	if err != nil {
		return err
	}
	current, err := fileSHA256(exe)
	if err != nil {
		return errors.New("could not read the abcli binary to update")
	}
	dir := filepath.Dir(exe)
	var staged string
	defer func() {
		if staged != "" {
			os.Remove(staged)
		}
	}()
	// A release may be published between reading the checksums and the binary. Read the
	// checksums again and retry once before giving up.
	for attempt := 1; ; attempt++ {
		expected, err := releaseChecksum(ctx, client, base, name)
		if err != nil {
			return err
		}
		if expected == current {
			fmt.Fprintf(out, "abcli is up to date (%s).\n", binaryVersion(ctx, exe))
			return nil
		}
		if staged == "" {
			file, err := os.CreateTemp(dir, ".abcli-update-*")
			if err != nil {
				return fmt.Errorf("cannot write to %s; reinstall abcli there with the permissions it needs", dir)
			}
			staged = file.Name()
			file.Close()
		}
		got, err := download(ctx, client, base+name, staged)
		if err != nil {
			return err
		}
		if got == expected {
			break
		}
		if attempt == 2 {
			return fmt.Errorf("the downloaded %s did not match its published checksum", name)
		}
	}
	mode := os.FileMode(0o755)
	if info, err := os.Stat(exe); err == nil {
		mode = info.Mode().Perm() | 0o111
	}
	if err := os.Chmod(staged, mode); err != nil {
		return err
	}
	previous := binaryVersion(ctx, exe)
	if err := replaceBinary(staged, exe); err != nil {
		return fmt.Errorf("could not replace %s: %w", exe, err)
	}
	staged = ""
	fmt.Fprintf(out, "Updated abcli from %s to %s.\n", previous, binaryVersion(ctx, exe))
	return nil
}

// replaceBinary moves the new binary over the old one. Windows can't overwrite a running
// executable but can rename it, so the old one moves aside first.
func replaceBinary(staged, exe string) error {
	if runtime.GOOS != "windows" {
		return os.Rename(staged, exe)
	}
	old := exe + ".old"
	os.Remove(old)
	if err := os.Rename(exe, old); err != nil {
		return err
	}
	if err := os.Rename(staged, exe); err != nil {
		os.Rename(old, exe)
		return err
	}
	os.Remove(old) // Fails while the old binary runs; the next update removes it.
	return nil
}

func releaseChecksum(ctx context.Context, client *http.Client, base, name string) (string, error) {
	res, err := get(ctx, client, base+"SHA256SUMS")
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var sum string
	scanner := bufio.NewScanner(io.LimitReader(res.Body, 64<<10))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 || strings.TrimPrefix(fields[1], "*") != name {
			continue
		}
		if sum != "" {
			return "", fmt.Errorf("SHA256SUMS lists %s more than once", name)
		}
		if decoded, err := hex.DecodeString(fields[0]); err != nil || len(decoded) != sha256.Size {
			return "", fmt.Errorf("SHA256SUMS has an invalid checksum for %s", name)
		}
		sum = strings.ToLower(fields[0])
	}
	if sum == "" {
		return "", fmt.Errorf("the latest release has no %s", name)
	}
	return sum, nil
}

func download(ctx context.Context, client *http.Client, url, path string) (string, error) {
	res, err := get(ctx, client, url)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, hash), io.LimitReader(res.Body, maxBinary+1))
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return "", errors.New("could not download the update")
	}
	if n > maxBinary {
		return "", errors.New("the update is larger than expected")
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func get(ctx context.Context, client *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach the release server: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		res.Body.Close()
		return nil, fmt.Errorf("the release server answered HTTP %d for %s", res.StatusCode, url)
	}
	return res, nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

// binaryVersion asks a binary for its version, for messages.
func binaryVersion(ctx context.Context, exe string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, exe, "--version").Output()
	if version := strings.TrimSpace(string(out)); err == nil && version != "" && !strings.ContainsAny(version, "\n") {
		return version
	}
	return "an unknown version"
}
