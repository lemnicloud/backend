package platform

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// ProvisionKproxy imports existing CertMagic assets into namespace-encrypted
// backend storage and provisions a new edge credential without printing it.
// Operator CLI work is intentionally outside namespace activity.
func ProvisionKproxy(app core.App, edgeID, source, envFile, backendURL string) (int, error) {
	edge, err := app.FindRecordById("edges", edgeID)
	if err != nil {
		return 0, err
	}
	u, err := url.Parse(backendURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Path != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return 0, fmt.Errorf("invalid backend URL")
	}
	if _, err = os.Stat(envFile); !os.IsNotExist(err) {
		return 0, fmt.Errorf("credential file must not already exist")
	}
	snapshot, err := renderKproxySnapshot(app, edge)
	if err != nil {
		return 0, err
	}
	uploaded := map[string]bool{}
	for _, cert := range snapshot.Certificates {
		for _, name := range cert.Names {
			uploaded[name] = true
		}
	}
	needs, err := certificateNeeds(app, edge)
	if err != nil {
		return 0, err
	}
	// The import covers service and custom-domain certificates. S3 certificates are new.
	needed := map[string]string{}
	for _, n := range needs {
		if !n.storage && !uploaded[n.subject] {
			needed[n.subject] = n.scope
		}
	}
	type asset struct {
		scope, path string
		value       []byte
	}
	var assets []asset
	scopes := map[string]bool{}
	covered := map[string]bool{}
	err = filepath.WalkDir(filepath.Join(source, "certificates"), func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".crt") {
			return nil
		}
		chain, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		key, err := os.ReadFile(strings.TrimSuffix(path, ".crt") + ".key")
		if err != nil {
			return err
		}
		pair, err := tls.X509KeyPair(chain, key)
		if err != nil {
			return err
		}
		leaf, err := x509.ParseCertificate(pair.Certificate[0])
		if err != nil {
			return err
		}
		if !leaf.NotAfter.After(time.Now()) {
			return nil
		}
		for subject, scope := range needed {
			match := false
			for _, name := range leaf.DNSNames {
				if strings.EqualFold(subject, name) {
					match = true
				}
			}
			if !match {
				continue
			}
			covered[subject] = true
			scopes[scope] = true
			for _, ext := range []string{".key", ".crt", ".json"} {
				file := strings.TrimSuffix(path, ".crt") + ext
				value, err := os.ReadFile(file)
				if err != nil {
					return err
				}
				relative, err := filepath.Rel(source, file)
				if err != nil {
					return err
				}
				assets = append(assets, asset{scope, filepath.ToSlash(relative), value})
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for subject := range needed {
		if !covered[subject] {
			return 0, fmt.Errorf("no usable existing certificate for %s", subject)
		}
	}
	err = filepath.WalkDir(filepath.Join(source, "acme"), func(path string, entry fs.DirEntry, walkErr error) error {
		if os.IsNotExist(walkErr) {
			return nil
		}
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !strings.Contains(filepath.ToSlash(path), "/users/") {
			return nil
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		value, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for scope := range scopes {
			assets = append(assets, asset{scope, filepath.ToSlash(relative), value})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	token := make([]byte, 32)
	if _, err = rand.Read(token); err != nil {
		return 0, err
	}
	credential := base64.RawURLEncoding.EncodeToString(token)
	digest := sha256.Sum256([]byte(credential))
	quote := func(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }
	body := "KPROXY_BACKEND=" + quote(backendURL) + "\nKPROXY_EDGE_ID=" + quote(edgeID) + "\nKPROXY_TOKEN=" + quote(credential) + "\n"
	if err = os.MkdirAll(filepath.Dir(envFile), 0700); err != nil {
		return 0, err
	}
	temp, err := os.CreateTemp(filepath.Dir(envFile), ".kproxy-env-")
	if err != nil {
		return 0, err
	}
	defer os.Remove(temp.Name())
	defer temp.Close()
	if _, err = temp.WriteString(body); err != nil {
		return 0, err
	}
	if err = temp.Sync(); err != nil {
		return 0, err
	}
	linked := false
	err = app.RunInTransaction(func(tx core.App) error {
		for _, item := range assets {
			if err := (edgeAssetStorage{tx, item.scope}).Store(context.Background(), item.path, item.value); err != nil {
				return err
			}
		}
		record, err := tx.FindRecordById("edges", edgeID)
		if err != nil {
			return err
		}

		record.Set("token_hash", hex.EncodeToString(digest[:]))
		if err = tx.Save(record); err != nil {
			return err
		}
		if err := os.Link(temp.Name(), envFile); err != nil {
			return err
		}
		linked = true
		return nil
	})
	if err != nil {
		if linked {
			_ = os.Remove(envFile)
		}
		return 0, err
	}
	return len(covered), nil
}
