package platform

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	maxCertificateBytes   = 128 << 10
	certificateRenewAhead = 30 * 24 * time.Hour
)

var certificateKeyMu sync.Mutex

type validatedDomainCertificate struct {
	Leaf        *x509.Certificate
	Fingerprint string
	Trust       string
}

// Private CA mode is explicit. It still checks the hostname, dates, EKU, key pair
// and every supplied issuer link; readiness pins the accepted leaf.
func validateDomainCertificate(host, certPEM, keyPEM string, allowPrivate bool, now time.Time) (*validatedDomainCertificate, error) {
	if len(certPEM) > maxCertificateBytes || len(keyPEM) > maxCertificateBytes {
		return nil, errors.New("Certificate and key files must each be at most 128 KiB.")
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, errors.New("Upload a PEM certificate chain and its matching unencrypted PEM private key.")
	}
	var certs []*x509.Certificate
	for rest := []byte(certPEM); len(bytes.TrimSpace(rest)) > 0; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil || block.Type != "CERTIFICATE" {
			return nil, errors.New("The certificate file must contain only PEM certificates, leaf first.")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil, errors.New("The certificate file contains an invalid certificate.")
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 || !bytes.Equal(pair.Certificate[0], certs[0].Raw) {
		return nil, errors.New("Put the domain certificate first, followed by its issuer chain.")
	}
	leaf := certs[0]
	if leaf.IsCA {
		return nil, errors.New("Upload a server certificate, not a CA certificate.")
	}
	if err := leaf.VerifyHostname(host); err != nil {
		return nil, errors.New("The certificate does not cover this domain.")
	}
	for i, c := range certs {
		if now.Before(c.NotBefore) || !now.Before(c.NotAfter) {
			return nil, errors.New("The certificate chain contains an expired or not-yet-valid certificate.")
		}
		if i+1 < len(certs) && c.CheckSignatureFrom(certs[i+1]) != nil {
			return nil, errors.New("The certificate chain is incomplete or out of order. Upload the leaf followed by its issuing intermediates.")
		}
	}
	intermediates := x509.NewCertPool()
	for _, c := range certs[1:] {
		intermediates.AddCert(c)
	}
	options := x509.VerifyOptions{DNSName: host, CurrentTime: now, Intermediates: intermediates, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	trust := "public"
	if _, err := leaf.Verify(options); err != nil {
		if !allowPrivate {
			return nil, errors.New("The certificate chain is not valid for public HTTPS. Include all issuing intermediates, or select origin/private CA for a certificate intentionally outside public trust.")
		}
		// The last supplied certificate stands in as the root. A lone leaf, such as a
		// Cloudflare Origin certificate, is its own root here: readiness pins it anyway.
		roots := x509.NewCertPool()
		roots.AddCert(certs[len(certs)-1])
		options.Roots = roots
		if _, err := leaf.Verify(options); err != nil {
			return nil, errors.New("The origin/private certificate is not valid for server authentication.")
		}
		trust = "private"
	}
	sum := sha256.Sum256(leaf.Raw)
	return &validatedDomainCertificate{Leaf: leaf, Fingerprint: hex.EncodeToString(sum[:]), Trust: trust}, nil
}

// certificateNameCovers reports whether a certificate name (possibly a one-label
// wildcard) matches host, following TLS hostname rules.
func certificateNameCovers(name, host string) bool {
	name, host = strings.ToLower(name), strings.ToLower(host)
	if name == host {
		return true
	}
	base, ok := strings.CutPrefix(name, "*.")
	_, parent, _ := strings.Cut(host, ".")
	return ok && parent == base
}

// Caddy caches an uploaded certificate under every name it lists and cannot keep
// it off other hostnames. So refuse names the platform or another service serves.
func domainCertificateConflict(app core.App, d *core.Record, names []string) string {
	others, err := app.FindAllRecords("domains", dbx.Not(dbx.HashExp{"service": d.GetString("service")}))
	if err != nil {
		return "Could not check the certificate's hostnames. Try again."
	}
	consoleHost := configString(app, "console.host")
	for _, name := range names {
		if !customHostnameAllowed(app, strings.TrimPrefix(strings.ToLower(name), "*.")) || (consoleHost != "" && certificateNameCovers(name, consoleHost)) {
			return "The certificate also lists " + name + ", which is reserved for the platform. Upload a certificate without platform hostnames."
		}
		for _, other := range others {
			if domainActive(app, other) && certificateNameCovers(name, other.GetString("hostname")) {
				return "The certificate also covers " + other.GetString("hostname") + ", which another service uses. Upload a certificate that covers only your hostnames."
			}
		}
	}
	return ""
}

func uploadedCertificateConflict(app core.App, d *core.Record) string {
	var names []string
	if err := d.UnmarshalJSONField("certificate_names", &names); err != nil {
		return "The stored certificate is unreadable. Upload it again."
	}
	return domainCertificateConflict(app, d, names)
}

// The wrapping key lives beside the database but is not in it, so a database copy
// alone does not expose private keys. Back it up with the data directory: without
// it, stored certificate keys cannot be decrypted.
func domainCertificateAEAD(app core.App) (cipher.AEAD, error) {
	certificateKeyMu.Lock()
	defer certificateKeyMu.Unlock()
	path := filepath.Join(app.DataDir(), "domain-certificate.key")
	key, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key = make([]byte, 32)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		err = os.WriteFile(path, key, 0o600)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("invalid domain certificate wrapping key")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// The domain id is the additional data, so a ciphertext can't be moved to another domain.
func encryptDomainKey(app core.App, id, key string) (string, error) {
	aead, err := domainCertificateAEAD(app)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, []byte(key), []byte(id))), nil
}

func decryptDomainKey(app core.App, id, encrypted string) (string, error) {
	aead, err := domainCertificateAEAD(app)
	if err != nil {
		return "", err
	}
	data, err := base64.StdEncoding.DecodeString(encrypted)
	if err != nil || len(data) < aead.NonceSize() {
		return "", errors.New("invalid encrypted domain certificate key")
	}
	key, err := aead.Open(nil, data[:aead.NonceSize()], data[aead.NonceSize():], []byte(id))
	return string(key), err
}

func domainForAdmin(e *core.RequestEvent) (*core.Record, error) {
	svc, err := domainService(e, "admins")
	if err != nil {
		return nil, err
	}
	d, err := e.App.FindRecordById("domains", e.Request.PathValue("domain"))
	if err != nil || d.GetString("service") != svc.Id {
		return nil, e.NotFoundError("Domain not found.", nil)
	}
	return d, nil
}

// updateDomain applies change to a fresh copy of the domain inside a transaction and
// responds with the saved record.
func updateDomain(e *core.RequestEvent, id string, change func(tx core.App, d *core.Record)) error {
	var saved *core.Record
	err := e.App.RunInTransaction(func(tx core.App) error {
		d, err := tx.FindRecordById("domains", id)
		if err != nil {
			return err
		}
		change(tx, d)
		saved = d
		return tx.Save(d)
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, saved)
}

// An active domain goes back to configuring until the probe sees the new certificate.
func resetDomainHTTPS(tx core.App, d *core.Record) {
	d.Set("https_checked_at", "")
	if domainActive(tx, d) {
		d.Set("status", "configuring")
		if d.GetDateTime("dns_failed_since").IsZero() {
			d.Set("last_error", "")
		}
	}
}

func (p *Platform) setDomainVerification(e *core.RequestEvent) error {
	d, err := domainForAdmin(e)
	if err != nil {
		return err
	}
	var body struct {
		Method string `json:"method"`
	}
	if err := e.BindBody(&body); err != nil || (body.Method != "cname" && body.Method != "txt") {
		return e.BadRequestError("Choose CNAME or TXT verification.", nil)
	}
	return updateDomain(e, d.Id, func(tx core.App, d *core.Record) {
		if d.GetString("verification_method") == body.Method {
			return
		}
		d.Set("verification_method", body.Method)
		if d.GetString("verification_token") == "" {
			d.Set("verification_token", rand.Text())
		}
		// Switching never keeps a domain live on the old proof: it must verify again.
		for _, field := range []string{"verified_at", "verified_target", "last_checked_at", "https_checked_at", "dns_failed_since"} {
			d.Set(field, "")
		}
		d.Set("status", "pending")
		d.Set("last_error", "Verification method changed. Set the DNS record, then check DNS again.")
	})
}

func (p *Platform) putDomainCertificate(e *core.RequestEvent) error {
	d, err := domainForAdmin(e)
	if err != nil {
		return err
	}
	e.Request.Body = http.MaxBytesReader(e.Response, e.Request.Body, 4*maxCertificateBytes)
	var body struct {
		Certificate    string `json:"certificate"`
		PrivateKey     string `json:"private_key"`
		AllowPrivateCA bool   `json:"allow_private_ca"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Upload PEM files no larger than 128 KiB each.", nil)
	}
	cert, err := validateDomainCertificate(d.GetString("hostname"), body.Certificate, body.PrivateKey, body.AllowPrivateCA, time.Now())
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if conflict := domainCertificateConflict(e.App, d, cert.Leaf.DNSNames); conflict != "" {
		return e.BadRequestError(conflict, nil)
	}
	encrypted, err := encryptDomainKey(e.App, d.Id, body.PrivateKey)
	if err != nil {
		e.App.Logger().Error("encrypting domain certificate key", "domain", d.Id, "error", err)
		return e.InternalServerError("Could not securely store the certificate key.", nil)
	}
	return updateDomain(e, d.Id, func(tx core.App, d *core.Record) {
		d.Set("certificate_mode", "uploaded")
		d.Set("certificate_pem", body.Certificate)
		d.Set("certificate_key_encrypted", encrypted)
		d.Set("certificate_fingerprint", cert.Fingerprint)
		d.Set("certificate_issuer", cert.Leaf.Issuer.String())
		d.Set("certificate_names", cert.Leaf.DNSNames)
		d.Set("certificate_expires_at", cert.Leaf.NotAfter.UTC().Format(types.DefaultDateLayout))
		d.Set("certificate_trust", cert.Trust)
		resetDomainHTTPS(tx, d)
	})
}

func (p *Platform) automaticDomainCertificate(e *core.RequestEvent) error {
	d, err := domainForAdmin(e)
	if err != nil {
		return err
	}
	if configString(e.App, "edge.tls_ask_url") == "" {
		return e.BadRequestError("An operator must configure edge.tls_ask_url for automatic HTTPS.", nil)
	}
	return updateDomain(e, d.Id, func(tx core.App, d *core.Record) {
		for _, field := range []string{"certificate_pem", "certificate_key_encrypted", "certificate_fingerprint", "certificate_issuer", "certificate_expires_at", "certificate_trust"} {
			d.Set(field, "")
		}
		d.Set("certificate_names", nil)
		d.Set("certificate_mode", "automatic")
		resetDomainHTTPS(tx, d)
	})
}

// Readiness for uploaded certificates pins the accepted leaf instead of trusting a
// private issuer globally. Hostname and validity are still checked for every mode;
// a chain is verified against system roots only for publicly trusted uploads.
func probeUploadedDomainHTTPS(ctx context.Context, d *core.Record) error {
	host := d.GetString("hostname")
	config := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 {
			return errors.New("no peer certificate")
		}
		leaf := state.PeerCertificates[0]
		if sum := sha256.Sum256(leaf.Raw); hex.EncodeToString(sum[:]) != d.GetString("certificate_fingerprint") {
			return errors.New("edge is serving a different certificate")
		}
		if err := leaf.VerifyHostname(host); err != nil {
			return err
		}
		if now := time.Now(); now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
			return errors.New("certificate is not currently valid")
		}
		if d.GetString("certificate_trust") != "public" {
			return nil
		}
		intermediates := x509.NewCertPool()
		for _, c := range state.PeerCertificates[1:] {
			intermediates.AddCert(c)
		}
		_, err := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: intermediates})
		return err
	}
	transport := &http.Transport{TLSClientConfig: config, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", "127.0.0.1:443")
	}}
	return probeDomainHTTPSWithTransport(ctx, host, d.Id, transport)
}

// uploadedCertificateTLS renders the Caddy pieces for active uploaded certificates:
// PEM pairs tagged per domain, and an SNI policy per hostname that selects only that
// tag. Pass domains sorted by hostname so the rendered JSON is stable.
func uploadedCertificateTLS(app core.App, domains []*core.Record) (pairs, policies []any, hosts []string) {
	for _, d := range domains {
		if d.GetString("certificate_mode") != "uploaded" {
			continue
		}
		if conflict := uploadedCertificateConflict(app, d); conflict != "" {
			continue
		}
		key, err := decryptDomainKey(app, d.Id, d.GetString("certificate_key_encrypted"))
		if err != nil {
			app.Logger().Warn("decrypting domain certificate key", "domain", d.Id, "error", err)
			continue
		}
		tag := "angelcloud-domain-" + d.Id
		host := d.GetString("hostname")
		hosts = append(hosts, host)
		pairs = append(pairs, map[string]any{"certificate": d.GetString("certificate_pem"), "key": key, "tags": []string{tag}})
		policies = append(policies, map[string]any{"match": map[string]any{"sni": []string{host}}, "certificate_selection": map[string]any{"any_tag": []string{tag}}})
	}
	return pairs, policies, hosts
}
