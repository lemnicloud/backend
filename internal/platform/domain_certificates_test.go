package platform

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tools/types"
)

// testCertificate returns a PEM chain (leaf, then CA) and the leaf's PEM key.
func testCertificate(t testing.TB, names []string, notAfter time.Time) (chain, key string) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Test Origin CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(365 * 24 * time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ = x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), DNSNames: names, NotBefore: time.Now().Add(-time.Hour), NotAfter: notAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, KeyUsage: x509.KeyUsageDigitalSignature}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, ca, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalPKCS8PrivateKey(leafKey)
	chain = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})) + string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}))
	return chain, string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

func TestValidateDomainCertificate(t *testing.T) {
	host := "app.customer.com"
	chain, key := testCertificate(t, []string{"*.customer.com"}, time.Now().Add(90*24*time.Hour))
	if _, err := validateDomainCertificate(host, chain, key, false, time.Now()); err == nil {
		t.Fatal("accepted a private CA chain as public")
	}
	cert, err := validateDomainCertificate(host, chain, key, true, time.Now())
	if err != nil || cert.Trust != "private" || cert.Fingerprint == "" {
		t.Fatalf("private CA chain: %+v, %v", cert, err)
	}
	if _, err := validateDomainCertificate("other.example.com", chain, key, true, time.Now()); err == nil {
		t.Fatal("accepted a certificate for another hostname")
	}
	_, otherKey := testCertificate(t, []string{host}, time.Now().Add(time.Hour))
	if _, err := validateDomainCertificate(host, chain, otherKey, true, time.Now()); err == nil {
		t.Fatal("accepted a mismatched key")
	}
	leafOnly := chain[:strings.Index(chain, "-----END CERTIFICATE-----")+len("-----END CERTIFICATE-----\n")]
	if cert, err := validateDomainCertificate(host, leafOnly, key, true, time.Now()); err != nil || cert.Trust != "private" {
		t.Fatalf("lone origin leaf: %v", err)
	}
	if _, err := validateDomainCertificate(host, leafOnly+leafOnly, key, true, time.Now()); err == nil {
		t.Fatal("accepted a chain whose links don't sign each other")
	}
	if _, err := validateDomainCertificate(host, chain, key, true, time.Now().Add(100*24*time.Hour)); err == nil {
		t.Fatal("accepted an expired certificate")
	}
}

func TestDomainKeyEncryption(t *testing.T) {
	app, _, d := domainFixture(t)
	sealed, err := encryptDomainKey(app, d.Id, "secret key")
	if err != nil || strings.Contains(sealed, "secret") {
		t.Fatalf("sealed = %q, %v", sealed, err)
	}
	if key, err := decryptDomainKey(app, d.Id, sealed); err != nil || key != "secret key" {
		t.Fatalf("opened = %q, %v", key, err)
	}
	if _, err := decryptDomainKey(app, "otherdomain", sealed); err == nil {
		t.Fatal("ciphertext opened under another domain")
	}
}

func TestDomainTXTVerification(t *testing.T) {
	app, svc, d := domainFixture(t)
	d.Set("verification_method", "txt")
	d.Set("verification_token", "token-1")
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
	target := domainTarget(app, svc)
	if err := saveDomainTXT(app, d.Id, target, "token-1", []string{"unrelated"}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, _ = app.FindRecordById("domains", d.Id); domainActive(app, d) {
		t.Fatal("verified without the token")
	}
	if err := saveDomainTXT(app, d.Id, target, "token-1", []string{"unrelated", "token-1"}, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	if d, _ = app.FindRecordById("domains", d.Id); !domainActive(app, d) {
		t.Fatalf("TXT not verified: %s", d.GetString("last_error"))
	}
	// A proxied CNAME is hidden, so a service rename must not drop a TXT-verified domain.
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("name", "renamed")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	if d, _ = app.FindRecordById("domains", d.Id); !domainActive(app, d) {
		t.Fatal("rename dropped a TXT-verified domain")
	}
}

func uploadTestCertificate(t testing.TB, app core.App, d *core.Record, names []string) {
	t.Helper()
	chain, key := testCertificate(t, names, time.Now().Add(90*24*time.Hour))
	sealed, err := encryptDomainKey(app, d.Id, key)
	if err != nil {
		t.Fatal(err)
	}
	d.Set("certificate_mode", "uploaded")
	d.Set("certificate_pem", chain)
	d.Set("certificate_key_encrypted", sealed)
	d.Set("certificate_names", names)
	d.Set("certificate_trust", "private")
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
}

func TestUploadedCertificateCaddyConfig(t *testing.T) {
	app, svc, d := domainFixture(t)
	if err := saveDomainDNS(app, d.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	d, _ = app.FindRecordById("domains", d.Id)
	uploadTestCertificate(t, app, d, []string{"*.customer.com"})
	edge := mustCreate(t, app, "edges", map[string]any{"name": "edge", "admin_url": "http://127.0.0.1:2019"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Apps struct {
			TLS struct {
				Certificates struct {
					Automate []string `json:"automate"`
					LoadPEM  []struct {
						Key  string   `json:"key"`
						Tags []string `json:"tags"`
					} `json:"load_pem"`
				} `json:"certificates"`
			} `json:"tls"`
			HTTP struct {
				Servers map[string]struct {
					Policies []struct {
						Match     map[string][]string `json:"match"`
						Selection map[string][]string `json:"certificate_selection"`
					} `json:"tls_connection_policies"`
				} `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	tag := "angelcloud-domain-" + d.Id
	certs := cfg.Apps.TLS.Certificates
	if len(certs.LoadPEM) != 1 || certs.LoadPEM[0].Tags[0] != tag || !strings.Contains(certs.LoadPEM[0].Key, "PRIVATE KEY") || len(certs.Automate) != 0 {
		t.Fatalf("certificates = %+v", certs)
	}
	policies := cfg.Apps.HTTP.Servers["https"].Policies
	if len(policies) != 2 || policies[0].Match["sni"][0] != "app.customer.com" || policies[0].Selection["any_tag"][0] != tag {
		t.Fatalf("connection policies = %+v", policies)
	}

	// Another service verifies a name the wildcard covers: the upload must stop loading.
	shop := mustCreate(t, app, "services", map[string]any{
		"namespace": svc.GetString("namespace"), "name": "shop", "type": "web", "repo_url": "https://git.example.com/shop.git",
		"runtime": svc.GetString("runtime"), "entrypoint": "./shop", "tier": svc.GetString("tier"),
	})
	other := mustCreate(t, app, "domains", map[string]any{"hostname": "shop.customer.com", "namespace": svc.GetString("namespace"), "service": shop.Id, "status": "pending"})
	other.Set("verification_method", "txt")
	other.Set("verified_at", types.NowDateTime())
	if err := app.Save(other); err != nil {
		t.Fatal(err)
	}
	if conflict := uploadedCertificateConflict(app, d); !strings.Contains(conflict, "shop.customer.com") {
		t.Fatalf("conflict = %q", conflict)
	}
	if raw, err = renderCaddyConfig(app, edge); err != nil || strings.Contains(string(raw), "load_pem") {
		t.Fatalf("overlapping certificate still loaded: %v", err)
	}
	if conflict := domainCertificateConflict(app, d, []string{"app.customer.com", "*.apps.example.com"}); conflict == "" {
		t.Fatal("accepted a certificate listing platform hostnames")
	}
}
