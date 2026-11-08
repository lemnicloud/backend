package platform

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/crypto/ssh"
)

// Secrets are a namespace's credentials for the platform to use on its behalf: Git over HTTPS or
// SSH, and S3 keys. Readers see them without values. Writers create, replace and delete them. A
// value is never returned, apart from an S3 secret once, as it's created. See docs/secrets.md.

const (
	secretGitHTTPS = "git_https"
	secretGitSSH   = "git_ssh"
	secretS3       = "s3"

	maxSecretName       = 64
	maxSecretUsername   = 255
	maxSecretPassword   = 4096
	maxSecretPrivateKey = 16384
	maxSecretPassphrase = 1024
)

type cachedStorageKey struct {
	id, namespace, secret string
}

// storageKeyCache keeps S3 secrets in memory, so a signed request doesn't decrypt one every time.
type storageKeyCache struct {
	mu   sync.RWMutex
	byID map[string]cachedStorageKey
}

func (c *storageKeyCache) get(id string) (cachedStorageKey, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	k, ok := c.byID[id]
	return k, ok
}

func (c *storageKeyCache) put(k cachedStorageKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byID == nil {
		c.byID = map[string]cachedStorageKey{}
	}
	c.byID[k.id] = k
}

func (c *storageKeyCache) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byID, id)
}

func (p *Platform) bindSecretRoutes(se *core.ServeEvent) {
	se.Router.GET("/api/namespaces/{id}/secrets", p.listSecrets).Bind(apis.RequireAuth("users"))
	se.Router.POST("/api/namespaces/{id}/secrets", requireApproved(p.createSecret)).Bind(apis.RequireAuth("users"))
	se.Router.PATCH("/api/namespaces/{id}/secrets/{secret}", requireApproved(p.updateSecret)).Bind(apis.RequireAuth("users"))
	se.Router.DELETE("/api/namespaces/{id}/secrets/{secret}", requireApproved(p.deleteSecret)).Bind(apis.RequireAuth("users"))
}

// secretNamespace is the namespace in the path, when the user holds role in it.
func secretNamespace(e *core.RequestEvent, role string) (*core.Record, error) {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || e.Auth == nil || !slices.Contains(ns.GetStringSlice(role), e.Auth.Id) {
		return nil, apis.NewNotFoundError("Namespace not found.", nil)
	}
	return ns, nil
}

// secretView is a secret as the API shows it: never a value.
func secretView(r *core.Record) map[string]any {
	return map[string]any{
		"id": r.Id, "name": r.GetString("name"), "kind": r.GetString("kind"),
		"username": r.GetString("username"), "public_key": r.GetString("public_key"), "fingerprint": r.GetString("fingerprint"),
		"access_key_id": r.GetString("access_key_id"), "created_by": r.GetString("created_by"),
		"created": r.GetDateTime("created"), "updated": r.GetDateTime("updated"),
	}
}

func (p *Platform) listSecrets(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "readers")
	if err != nil {
		return err
	}
	rows, err := e.App.FindRecordsByFilter("secrets", "namespace = {:n}", "name", 0, 0, dbx.Params{"n": ns.Id})
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, secretView(r))
	}
	return e.JSON(200, out)
}

type secretBody struct {
	Kind       string  `json:"kind"`
	Name       *string `json:"name"`
	Username   *string `json:"username"`
	Password   *string `json:"password"`
	PrivateKey *string `json:"private_key"`
	Passphrase *string `json:"passphrase"`
	Generate   bool    `json:"generate"`
}

func cleanSecretName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", errors.New("Name the secret.")
	}
	if len(name) > maxSecretName {
		return "", errors.New("A name can be up to 64 characters.")
	}
	if strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", errors.New("A name can't include control characters.")
	}
	return name, nil
}

// sshKey checks a pasted private key, opening it with its passphrase, and returns its public key
// and fingerprint.
func sshKey(private, passphrase string) (publicKey, fingerprint string, err error) {
	if len(private) > maxSecretPrivateKey {
		return "", "", errors.New("A private key can be up to 16 KB.")
	}
	if len(passphrase) > maxSecretPassphrase {
		return "", "", errors.New("A passphrase can be up to 1024 characters.")
	}
	key, err := ssh.ParseRawPrivateKey([]byte(private))
	var missing *ssh.PassphraseMissingError
	switch {
	case err == nil && passphrase != "":
		return "", "", errors.New("This key has no passphrase. Leave the passphrase empty.")
	case errors.As(err, &missing) && passphrase == "":
		return "", "", errors.New("This key is protected by a passphrase. Enter it too.")
	case errors.As(err, &missing):
		key, err = ssh.ParseRawPrivateKeyWithPassphrase([]byte(private), []byte(passphrase))
		if errors.Is(err, x509.IncorrectPasswordError) {
			return "", "", errors.New("The passphrase doesn't open this key.")
		}
	}
	if err != nil {
		return "", "", errors.New("Paste a private key in OpenSSH or PEM form.")
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return "", "", errors.New("This kind of key isn't supported.")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))), ssh.FingerprintSHA256(signer.PublicKey()), nil
}

// generateSSHKey makes an Ed25519 key, named after where it's used, so it's recognizable among
// a repository's deploy keys.
func generateSSHKey(comment string) (private, publicKey, fingerprint string, err error) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", "", "", err
	}
	block, err := ssh.MarshalPrivateKey(priv, comment)
	if err != nil {
		return "", "", "", err
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return "", "", "", err
	}
	pub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return string(pem.EncodeToMemory(block)), pub + " " + comment, ssh.FingerprintSHA256(signer.PublicKey()), nil
}

// applySecretValues sets the kind's values on r from body. On an update, a value left out stays.
func applySecretValues(r *core.Record, ns *core.Record, body secretBody, creating bool) error {
	switch r.GetString("kind") {
	case secretGitHTTPS:
		if body.Username != nil {
			username := strings.TrimSpace(*body.Username)
			if len(username) > maxSecretUsername || strings.ContainsAny(username, ":@/") || strings.IndexFunc(username, unicode.IsControl) >= 0 {
				return errors.New("Enter a username without :, @, / or control characters.")
			}
			r.Set("username", username)
		}
		if body.Password != nil {
			if len(*body.Password) > maxSecretPassword {
				return errors.New("A password can be up to 4096 characters.")
			}
			r.Set("password", *body.Password)
		}
		password, _ := r.GetRaw("password").(string)
		if r.GetString("username") == "" && password == "" && (creating || body.Password != nil) {
			return errors.New("Enter a username, a password, or both.")
		}
	case secretGitSSH:
		switch {
		case body.Generate:
			private, pub, fingerprint, err := generateSSHKey("angelcloud " + ns.GetString("slug") + "/" + r.GetString("name"))
			if err != nil {
				return err
			}
			r.Set("private_key", private)
			r.Set("passphrase", "")
			r.Set("public_key", pub)
			r.Set("fingerprint", fingerprint)
		case body.PrivateKey != nil:
			passphrase := ""
			if body.Passphrase != nil {
				passphrase = *body.Passphrase
			}
			pub, fingerprint, err := sshKey(strings.TrimSpace(*body.PrivateKey)+"\n", passphrase)
			if err != nil {
				return err
			}
			r.Set("private_key", strings.TrimSpace(*body.PrivateKey)+"\n")
			r.Set("passphrase", passphrase)
			r.Set("public_key", pub)
			r.Set("fingerprint", fingerprint)
		case creating:
			return errors.New("Generate a key, or paste one.")
		}
	case secretS3:
		if creating {
			r.Set("access_key_id", "ac"+randomHex(9))
			r.Set("secret", randomHex(20))
		}
	default:
		return errors.New("Choose Git over HTTPS, Git over SSH or S3.")
	}
	return nil
}

// secretNameTaken reports whether another secret in the namespace has this name, in any case.
func secretNameTaken(app core.App, namespaceID, name, except string) bool {
	var n int
	_ = app.DB().NewQuery(`SELECT COUNT(*) FROM secrets WHERE namespace = {:ns} AND name = {:name} COLLATE NOCASE AND id != {:id}`).
		Bind(dbx.Params{"ns": namespaceID, "name": name, "id": except}).Row(&n)
	return n > 0
}

func (p *Platform) createSecret(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	var body secretBody
	if err := e.BindBody(&body); err != nil || body.Name == nil {
		return e.BadRequestError("Name the secret and choose its kind.", nil)
	}
	name, err := cleanSecretName(*body.Name)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if body.Kind == secretS3 && configString(e.App, storageDomainKey) == "" {
		return e.BadRequestError("S3 isn't set up on this platform.", nil)
	}
	col, err := e.App.FindCollectionByNameOrId("secrets")
	if err != nil {
		return err
	}
	r := core.NewRecord(col)
	r.Set("id", core.GenerateDefaultRandomId())
	r.Set("namespace", ns.Id)
	r.Set("name", name)
	r.Set("kind", body.Kind)
	r.Set("created_by", e.Auth.Id)
	if err := applySecretValues(r, ns, body, true); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		if secretNameTaken(tx, ns.Id, name, "") {
			return e.BadRequestError("A secret named "+name+" already exists.", nil)
		}
		return tx.Save(r)
	})
	if err != nil {
		return err
	}
	out := secretView(r)
	if body.Kind == secretS3 {
		secret, _ := r.GetRaw("secret").(string)
		p.storageKeys.put(cachedStorageKey{id: r.GetString("access_key_id"), namespace: ns.Id, secret: secret})
		// The one time it's shown.
		out["secret"] = secret
	}
	return e.JSON(200, out)
}

func (p *Platform) updateSecret(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	r, err := e.App.FindRecordById("secrets", e.Request.PathValue("secret"))
	if err != nil || r.GetString("namespace") != ns.Id {
		return apis.NewNotFoundError("Secret not found.", nil)
	}
	var body secretBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid body.", nil)
	}
	if body.Name != nil {
		name, err := cleanSecretName(*body.Name)
		if err != nil {
			return e.BadRequestError(err.Error(), nil)
		}
		r.Set("name", name)
	}
	if err := applySecretValues(r, ns, body, false); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		if secretNameTaken(tx, ns.Id, r.GetString("name"), r.Id) {
			return e.BadRequestError("A secret named "+r.GetString("name")+" already exists.", nil)
		}
		return tx.Save(r)
	})
	if err != nil {
		return err
	}
	return e.JSON(200, secretView(r))
}

func (p *Platform) deleteSecret(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	r, err := e.App.FindRecordById("secrets", e.Request.PathValue("secret"))
	if err != nil || r.GetString("namespace") != ns.Id {
		return apis.NewNotFoundError("Secret not found.", nil)
	}
	access := r.GetString("access_key_id")
	if err := e.App.Delete(r); err != nil {
		return err
	}
	if access != "" {
		p.storageKeys.forget(access)
	}
	return e.NoContent(204)
}

// storageSecret finds the S3 secret for an access key.
func (p *Platform) storageSecret(accessKeyID string) (cachedStorageKey, bool) {
	if k, ok := p.storageKeys.get(accessKeyID); ok {
		return k, true
	}
	row, err := p.app.FindFirstRecordByFilter("secrets", "kind = 's3' && access_key_id = {:a}", dbx.Params{"a": accessKeyID})
	if err != nil {
		return cachedStorageKey{}, false
	}
	secret, err := sealedValue(p.app, row, "secret")
	if err != nil {
		p.app.Logger().Error("reading an S3 key", "secret", row.Id, "error", err)
		return cachedStorageKey{}, false
	}
	k := cachedStorageKey{id: accessKeyID, namespace: row.GetString("namespace"), secret: secret}
	p.storageKeys.put(k)
	return k, true
}
