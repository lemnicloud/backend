package platform

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/pocketbase/dbx"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

const (
	maxCertificateBytes = 32 << 10
	// Uploaded certificates travel inline in the one Caddy config every tenant shares.
	maxNamespaceCertificates = 10
	certificateRenewAhead    = 30 * 24 * time.Hour
)

var (
	certificateKeyMu sync.Mutex
	// The wrapping key, read once per data directory.
	certificateAEADs = map[string]cipher.AEAD{}
)

// parseDomainCertificate checks only that the certificate covers host, has no IP
// addresses, and matches the key: Caddy rejects the whole edge config over one
// mismatched pair. Trust, chain and dates are the user's concern.
func parseDomainCertificate(host, certPEM, keyPEM string) (*x509.Certificate, error) {
	if len(certPEM) > maxCertificateBytes || len(keyPEM) > maxCertificateBytes {
		return nil, errors.New("Certificate and key files must each be at most 32 KiB.")
	}
	pair, err := tls.X509KeyPair([]byte(certPEM), []byte(keyPEM))
	if err != nil {
		return nil, errors.New("Upload a PEM certificate and its matching unencrypted PEM private key.")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || leaf.VerifyHostname(host) != nil {
		return nil, errors.New("The certificate does not cover " + host + ".")
	}
	if len(leaf.IPAddresses) > 0 {
		return nil, errors.New("The certificate must not list IP addresses.")
	}
	return leaf, nil
}

// certificateNames are the names Caddy indexes a certificate under: its DNS names
// and, although browsers ignore it, its common name.
func certificateNames(leaf *x509.Certificate) []string {
	var names []string
	for _, name := range append([]string{leaf.Subject.CommonName}, leaf.DNSNames...) {
		if name = strings.ToLower(name); name != "" && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// certificateNameCovers reports whether a certificate name (possibly a one-label
// wildcard) matches host, following TLS hostname rules.
func certificateNameCovers(name, host string) bool {
	if name == host {
		return true
	}
	base, ok := strings.CutPrefix(name, "*.")
	_, parent, _ := strings.Cut(host, ".")
	return ok && parent == base
}

// Caddy serves a loaded certificate for any hostname it lists, unless a policy for
// that hostname selects another. So no name may reach the platform's hostnames or a
// hostname another service has verified. Checked at upload and at every render,
// because another service can verify an overlapping hostname later.
func domainCertificateConflict(app core.App, d *core.Record, names []string) string {
	return newDomainLookup(app).certificateConflict(d, names)
}

func (l *domainLookup) certificateConflict(d *core.Record, names []string) string {
	domains, err := l.allDomains()
	if err != nil {
		return "Could not check the certificate's names. Try again."
	}
	for _, name := range names {
		if !l.hostnameAllowed(strings.TrimPrefix(name, "*.")) {
			return "The certificate also lists " + name + ", which is reserved for the platform. Upload a certificate without platform hostnames."
		}
		for _, host := range l.platformHosts() {
			if host != "" && certificateNameCovers(name, host) {
				return "The certificate also lists " + name + ", which is reserved for the platform. Upload a certificate without platform hostnames."
			}
		}
		for _, other := range domains {
			if other.GetString("service") != d.GetString("service") && l.active(other) && certificateNameCovers(name, other.GetString("hostname")) {
				return "The certificate also covers " + other.GetString("hostname") + ", which another service uses. Upload a certificate that covers only your hostnames."
			}
		}
	}
	return ""
}

func uploadedCertificateConflict(app core.App, d *core.Record) string {
	return newDomainLookup(app).uploadedConflict(d)
}

func (l *domainLookup) uploadedConflict(d *core.Record) string {
	var names []string
	if err := d.UnmarshalJSONField("certificate_names", &names); err != nil {
		return "The stored certificate is unreadable. Upload it again."
	}
	return l.certificateConflict(d, names)
}

// The wrapping key lives beside the database but is not in it, so a database copy
// alone does not expose private keys. Back it up with the data directory: without
// it, stored certificate keys cannot be decrypted.
func domainCertificateAEAD(app core.App) (cipher.AEAD, error) {
	certificateKeyMu.Lock()
	defer certificateKeyMu.Unlock()
	path := filepath.Join(app.DataDir(), "domain-certificate.key")
	if aead, ok := certificateAEADs[path]; ok {
		return aead, nil
	}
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
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	certificateAEADs[path] = aead
	return aead, nil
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
		Certificate string `json:"certificate"`
		PrivateKey  string `json:"private_key"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Upload PEM files no larger than 32 KiB each.", nil)
	}
	uploaded, err := e.App.CountRecords("domains", dbx.HashExp{"namespace": d.GetString("namespace"), "certificate_mode": "uploaded"}, dbx.Not(dbx.HashExp{"id": d.Id}))
	if err != nil {
		return err
	}
	if uploaded >= maxNamespaceCertificates {
		return e.BadRequestError(fmt.Sprintf("A namespace can have up to %d uploaded certificates.", maxNamespaceCertificates), nil)
	}
	leaf, err := parseDomainCertificate(d.GetString("hostname"), body.Certificate, body.PrivateKey)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if conflict := domainCertificateConflict(e.App, d, certificateNames(leaf)); conflict != "" {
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
		d.Set("certificate_fingerprint", certificateFingerprint(leaf))
		d.Set("certificate_issuer", leaf.Issuer.String())
		d.Set("certificate_names", certificateNames(leaf))
		d.Set("certificate_expires_at", leaf.NotAfter.UTC().Format(types.DefaultDateLayout))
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
		for _, field := range []string{"certificate_pem", "certificate_key_encrypted", "certificate_fingerprint", "certificate_issuer", "certificate_expires_at"} {
			d.Set(field, "")
		}
		d.Set("certificate_names", nil)
		d.Set("certificate_mode", "automatic")
		resetDomainHTTPS(tx, d)
	})
}

func certificateFingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return hex.EncodeToString(sum[:])
}

// Readiness for an uploaded certificate only requires the edge to serve exactly
// that leaf, plus the binding's marker. Trust and validity are the user's concern.
func probeUploadedDomainHTTPS(ctx context.Context, d *core.Record) error {
	host := d.GetString("hostname")
	config := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 || certificateFingerprint(state.PeerCertificates[0]) != d.GetString("certificate_fingerprint") {
			return errors.New("edge is serving a different certificate")
		}
		return nil
	}
	transport := &http.Transport{TLSClientConfig: config, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", "127.0.0.1:443")
	}}
	return probeDomainHTTPSWithTransport(ctx, host, d.Id, transport)
}

// uploadedCertificateTLS renders the Caddy pieces for active uploaded certificates:
// PEM pairs tagged per domain, and an SNI policy per hostname that selects only that
// tag. Pass domains sorted by hostname so the rendered JSON is stable.
func uploadedCertificateTLS(app core.App, lookup *domainLookup, domains []*core.Record) (pairs, policies []any, hosts []string) {
	for _, d := range domains {
		if d.GetString("certificate_mode") != "uploaded" {
			continue
		}
		if lookup.uploadedConflict(d) != "" {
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
