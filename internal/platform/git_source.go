package platform

import (
	"encoding/pem"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/ssh"

	"angelcloud/backend/api"
)

// A repository is reached over HTTPS, https://host/path, or over SSH, ssh://[user@]host[:port]/path
// or the short git@host:path form. Credentials never go in the URL: they're a Git secret the
// service points at, so they're encrypted, and one secret can serve several services.

const (
	repoHTTPS = "https"
	repoSSH   = "ssh"
)

// scpLike is user@host:path, which git reads as SSH. A path can't start with //, which would
// read as a URL.
var scpLike = regexp.MustCompile(`^(?:([A-Za-z0-9._-]+)@)?([A-Za-z0-9.-]+):([A-Za-z0-9._~/-]+)$`)

// repoURLKind says how a repository is reached, or "" when the URL isn't one a runner fetches.
// A URL carrying credentials isn't one either: see repoURLCredentials.
func repoURLKind(s string) string {
	if m := scpLike.FindStringSubmatch(s); m != nil && !strings.HasPrefix(m[3], "/") && !strings.Contains(s, "://") {
		if strings.Trim(m[3], "/") == "" || !publicRepoHost(m[2]) {
			return ""
		}
		return repoSSH
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.Opaque != "" || u.RawQuery != "" || u.Fragment != "" || strings.Trim(u.Path, "/") == "" || !publicRepoHost(u.Hostname()) {
		return ""
	}
	switch u.Scheme {
	case "https":
		if u.User != nil {
			return ""
		}
		return repoHTTPS
	case "ssh":
		if _, hasPassword := u.User.Password(); hasPassword {
			return ""
		}
		return repoSSH
	}
	return ""
}

// repoURLCredentials reports whether an https URL carries a username or password.
func repoURLCredentials(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.User != nil
}

// secretKindFor is the kind of secret a repository URL takes.
func secretKindFor(repoKind string) string {
	if repoKind == repoSSH {
		return secretGitSSH
	}
	return secretGitHTTPS
}

// gitCredentials adds what a checkout needs from a service's Git secret: a username and
// password for HTTPS, or for SSH a private key, opened with its passphrase so the runner never
// needs it. They travel in the snapshot and are never stored on the runner.
func gitCredentials(app core.App, svc *core.Record, release *api.Release) error {
	// A branch signs in with its parent's Git secret.
	svc = familyRoot(app, svc)
	if svc.GetString("git_provider") == "github" {
		// Defence in depth: the installation token is a GitHub credential and must only
		// ever be presented to github.com, whatever URL the record carries.
		if repoURL, err := sealedValue(app, svc, "repo_url"); err != nil || repoURL == "" {
			return nil
		} else if u, err := url.Parse(repoURL); err != nil || u.Host != "github.com" || u.Scheme != "https" {
			return nil
		}
		installation, installErr := strconv.ParseInt(svc.GetString("git_installation"), 10, 64)
		repository, repoErr := strconv.ParseInt(svc.GetString("git_repo_id"), 10, 64)
		if installErr != nil || repoErr != nil {
			return nil
		}
		token, ok := githubTokens.cachedClone(installation, repository)
		if !ok {
			go warmGitHubCloneToken(app, installation, repository)
			return nil
		}
		release.GitUsername, release.GitPassword = "x-access-token", token
		return nil
	}
	id := svc.GetString("git_secret")
	if id == "" {
		return nil
	}
	secret, err := app.FindRecordById("secrets", id)
	if err != nil || secret.GetString("namespace") != svc.GetString("namespace") {
		return nil
	}
	switch secret.GetString("kind") {
	case secretGitHTTPS:
		password, err := sealedValue(app, secret, "password")
		if err != nil {
			return err
		}
		release.GitUsername, release.GitPassword = secret.GetString("username"), password
	case secretGitSSH:
		private, err := sealedValue(app, secret, "private_key")
		if err != nil {
			return err
		}
		passphrase, err := sealedValue(app, secret, "passphrase")
		if err != nil {
			return err
		}
		if passphrase != "" {
			if private, err = openSSHKey(private, passphrase); err != nil {
				return err
			}
		}
		release.GitSSHKey = private
	}
	return nil
}

// openSSHKey returns a passphrase-protected private key without its passphrase.
func openSSHKey(private, passphrase string) (string, error) {
	key, err := ssh.ParseRawPrivateKeyWithPassphrase([]byte(private), []byte(passphrase))
	if err != nil {
		return "", errors.New("opening the SSH key with its passphrase failed")
	}
	block, err := ssh.MarshalPrivateKey(key, "")
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(block)), nil
}
