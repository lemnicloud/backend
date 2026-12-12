package platform

import (
	"context"
	"crypto/cipher"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/internal/platformkey"
)

const (
	maxCertificateBytes = 32 << 10
	// Uploaded certificates travel inline in the one the proxy config every tenant shares.
	maxNamespaceCertificates = 10
	certificateRenewAhead    = 30 * 24 * time.Hour
)

// parseDomainCertificate checks only that the certificate covers host, has no IP
// addresses, and matches the key: the proxy rejects the whole edge config over one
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
	if problem := edgeKeyProblem(leaf.PublicKey); problem != "" {
		return nil, errors.New(problem)
	}
	return leaf, nil
}

// edgeKeyProblem says why the edge can't serve a certificate with this public key, or
// returns "". kproxy loads keys with rustls and ring: RSA of 2048 to 8192 bits, ECDSA on
// P-256 or P-384, and Ed25519.
func edgeKeyProblem(pub any) string {
	switch k := pub.(type) {
	case *rsa.PublicKey:
		if bits := k.N.BitLen(); bits < 2048 || bits > 8192 {
			return fmt.Sprintf("The certificate's RSA key has %d bits. Use an RSA key of 2048 to 8192 bits.", bits)
		}
	case *ecdsa.PublicKey:
		if k.Curve != elliptic.P256() && k.Curve != elliptic.P384() {
			return "The certificate's ECDSA key uses " + k.Curve.Params().Name + ". Use P-256 or P-384."
		}
	case ed25519.PublicKey:
	default:
		return "Use a certificate with an RSA, ECDSA (P-256 or P-384) or Ed25519 key."
	}
	return ""
}

// uploadedMaterial is a domain's decrypted certificate and key, and why the edge can't
// serve them, if it can't.
type uploadedMaterial struct {
	chain, key, problem string
}

// Decrypted uploads, by domain id and update time, so each render doesn't decrypt them again.
var uploadedMaterialCache sync.Map

func domainUploadedMaterial(app core.App, d *core.Record) (uploadedMaterial, error) {
	cacheKey := d.Id + "|" + d.GetString("updated")
	if v, ok := uploadedMaterialCache.Load(cacheKey); ok {
		return v.(uploadedMaterial), nil
	}
	chain, err := decryptDomainMaterial(app, d.Id, "certificate_pem", d.GetString("certificate_pem"))
	if err != nil {
		return uploadedMaterial{}, err
	}
	key, err := decryptDomainKey(app, d.Id, d.GetString("certificate_key_encrypted"))
	if err != nil {
		return uploadedMaterial{}, err
	}
	m := uploadedMaterial{chain: chain, key: key}
	if block, _ := pem.Decode([]byte(chain)); block == nil {
		m.problem = "The stored certificate is unreadable. Upload it again."
	} else if leaf, err := x509.ParseCertificate(block.Bytes); err != nil {
		m.problem = "The stored certificate is unreadable. Upload it again."
	} else {
		m.problem = edgeKeyProblem(leaf.PublicKey)
	}
	// Older entries for this domain are stale once it has a newer update time.
	uploadedMaterialCache.Range(func(k, _ any) bool {
		if id, _, _ := strings.Cut(k.(string), "|"); id == d.Id && k != cacheKey {
			uploadedMaterialCache.Delete(k)
		}
		return true
	})
	uploadedMaterialCache.Store(cacheKey, m)
	return m, nil
}

// certificateNames are the names the proxy indexes a certificate under: its DNS names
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

// the proxy serves a loaded certificate for any hostname it lists, unless a policy for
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
			if !sameDomainOwner(l.owner(other), l.owner(d)) && l.active(other) && certificateNameCovers(name, other.GetString("hostname")) {
				return "The certificate also covers " + other.GetString("hostname") + ", which another service or page uses. Upload a certificate that covers only your hostnames."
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
	if conflict := l.certificateConflict(d, names); conflict != "" {
		return conflict
	}
	// Uploads from before the key check: one the edge can't load is left out.
	if d.GetString("certificate_key_encrypted") != "" {
		m, err := domainUploadedMaterial(l.app, d)
		if err != nil {
			return "The stored certificate is unreadable. Upload it again."
		}
		return m.problem
	}
	return ""
}

// checkPlatformKey runs before the server starts. Existing credentials and
// encrypted data require restoring the original platform key.
func checkPlatformKey(app core.App) error {
	certificates, err := app.CountRecords("domains", dbx.Not(dbx.HashExp{"certificate_key_encrypted": ""}))
	if err != nil {
		return err
	}
	namespaces, err := app.CountRecords("namespaces", dbx.Not(dbx.HashExp{"encryption_key": ""}))
	if err != nil {
		return err
	}
	assets, err := app.CountRecords("kproxy_assets")
	if err != nil {
		return err
	}
	oauthClients, err := app.CountRecords("oauth_clients", dbx.Not(dbx.HashExp{"client_secret_sealed": ""}))
	if err != nil {
		return err
	}
	var oauthState int64
	for _, name := range []string{"oauth_requests", "oauth_tokens", "oauth_signing_keys"} {
		count, err := app.CountRecords(name)
		if err != nil {
			return err
		}
		oauthState += count
	}
	return platformkey.Ensure(app.DataDir(), certificates+namespaces+assets+oauthClients+oauthState > 0)
}

// The domain id is the additional data, so a ciphertext can't be moved to another domain.
func domainCertificateCipher(app core.App, id string) (cipher.AEAD, string, error) {
	d, err := app.FindRecordById("domains", id)
	if err != nil {
		return nil, "", err
	}
	ns, err := app.FindRecordById("namespaces", d.GetString("namespace"))
	if err != nil {
		return nil, "", err
	}
	aead, err := platformkey.CertificateCipher(app.DataDir(), ns.Id, ns.GetString("encryption_key"))
	return aead, ns.Id, err
}
func encryptDomainMaterial(app core.App, id, field, value string) (string, error) {
	aead, ns, err := domainCertificateCipher(app, id)
	if err != nil {
		return "", err
	}
	sealed, err := platformkey.SealField(aead, ns, "domains", id, field, value)
	return "ns1:" + sealed, err
}
func encryptDomainKey(app core.App, id, key string) (string, error) {
	return encryptDomainMaterial(app, id, "certificate_key_encrypted", key)
}
func decryptDomainKey(app core.App, id, encrypted string) (string, error) {
	return decryptDomainMaterial(app, id, "certificate_key_encrypted", encrypted)
}
func decryptDomainMaterial(app core.App, id, field, encrypted string) (string, error) {
	if strings.HasPrefix(encrypted, "ns1:") {
		aead, ns, err := domainCertificateCipher(app, id)
		if err != nil {
			return "", err
		}
		return platformkey.OpenField(aead, ns, "domains", id, field, strings.TrimPrefix(encrypted, "ns1:"))
	}
	// Legacy values are only retained for pre-migration fixtures and rollback reads.
	if field == "certificate_pem" {
		return encrypted, nil
	}
	aead, err := platformkey.AEAD(app.DataDir(), platformkey.DomainCertificates)
	if err != nil {
		return "", err
	}
	value, err := platformkey.Open(aead, encrypted, []byte(id))
	return string(value), err
}

func domainForAdmin(e *core.RequestEvent, kinds ...string) (domainOwner, *core.Record, error) {
	kind := "service"
	if len(kinds) > 0 {
		kind = kinds[0]
	}
	owner, err := domainOwnerFromRequest(e, kind, "admins")
	if err != nil {
		return owner, nil, err
	}
	d, err := e.App.FindRecordById("domains", e.Request.PathValue("domain"))
	if err != nil || d.GetString(owner.field()) != owner.id() {
		return owner, nil, e.NotFoundError("Domain not found.", nil)
	}
	return owner, d, nil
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
	return p.setDomainVerificationFor(e, "service")
}

func (p *Platform) setPageDomainVerification(e *core.RequestEvent) error {
	return p.setDomainVerificationFor(e, "page")
}

func (p *Platform) setDomainVerificationFor(e *core.RequestEvent, kind string) error {
	_, d, err := domainForAdmin(e, kind)
	if err != nil {
		return err
	}
	var body struct {
		Method string `json:"method"`
	}
	if err := e.BindBody(&body); err != nil || (body.Method != "cname" && body.Method != "txt") {
		return e.BadRequestError("Choose CNAME or TXT verification.", nil)
	}
	if body.Method == "cname" && d.GetBool("apex") {
		return e.BadRequestError("A root domain is verified with a TXT record: its CNAME is flattened, so DNS doesn't show it.", nil)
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
	return p.putDomainCertificateFor(e, "service")
}

func (p *Platform) putPageDomainCertificate(e *core.RequestEvent) error {
	return p.putDomainCertificateFor(e, "page")
}

func (p *Platform) putDomainCertificateFor(e *core.RequestEvent, kind string) error {
	_, d, err := domainForAdmin(e, kind)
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
	chain, err := encryptDomainMaterial(e.App, d.Id, "certificate_pem", body.Certificate)
	if err != nil {
		return e.InternalServerError("Could not securely store the certificate.", nil)
	}
	return updateDomain(e, d.Id, func(tx core.App, d *core.Record) {
		d.Set("certificate_mode", "uploaded")
		d.Set("certificate_pem", chain)
		d.Set("certificate_key_encrypted", encrypted)
		d.Set("certificate_fingerprint", certificateFingerprint(leaf))
		d.Set("certificate_issuer", leaf.Issuer.String())
		d.Set("certificate_names", certificateNames(leaf))
		d.Set("certificate_expires_at", leaf.NotAfter.UTC().Format(types.DefaultDateLayout))
		resetDomainHTTPS(tx, d)
	})
}

func (p *Platform) automaticDomainCertificate(e *core.RequestEvent) error {
	return p.automaticDomainCertificateFor(e, "service")
}

func (p *Platform) automaticPageDomainCertificate(e *core.RequestEvent) error {
	return p.automaticDomainCertificateFor(e, "page")
}

func (p *Platform) automaticDomainCertificateFor(e *core.RequestEvent, kind string) error {
	_, d, err := domainForAdmin(e, kind)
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
func probeUploadedDomainHTTPS(ctx context.Context, d *core.Record, edge string) error {
	host := d.GetString("hostname")
	config := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, InsecureSkipVerify: true}
	config.VerifyConnection = func(state tls.ConnectionState) error {
		if len(state.PeerCertificates) == 0 || certificateFingerprint(state.PeerCertificates[0]) != d.GetString("certificate_fingerprint") {
			return errors.New("edge is serving a different certificate")
		}
		return nil
	}
	transport := &http.Transport{TLSClientConfig: config, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", edge)
	}}
	return probeDomainHTTPSWithTransport(ctx, host, d.Id, transport)
}
