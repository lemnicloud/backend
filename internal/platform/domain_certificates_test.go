package platform

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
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

func TestParseDomainCertificate(t *testing.T) {
	host := "app.customer.com"
	chain, key := testCertificate(t, []string{host}, time.Now().Add(90*24*time.Hour))
	if leaf, err := parseDomainCertificate(host, chain, key); err != nil || certificateFingerprint(leaf) == "" {
		t.Fatalf("single-name certificate: %v", err)
	}
	// Trust and validity are not checked: an expired, privately issued certificate is accepted.
	expired, expiredKey := testCertificate(t, []string{host}, time.Now().Add(-time.Minute))
	if _, err := parseDomainCertificate(host, expired, expiredKey); err != nil {
		t.Fatalf("expired certificate: %v", err)
	}
	for _, names := range [][]string{{"*.customer.com"}, {"shop.customer.com", host}} {
		multi, multiKey := testCertificate(t, names, time.Now().Add(time.Hour))
		if _, err := parseDomainCertificate(host, multi, multiKey); err != nil {
			t.Errorf("refused a certificate for %v: %v", names, err)
		}
	}
	other, otherKey := testCertificate(t, []string{"other.example.com"}, time.Now().Add(time.Hour))
	if _, err := parseDomainCertificate(host, other, otherKey); err == nil {
		t.Error("accepted a certificate that does not cover the domain")
	}
	_, mismatchedKey := testCertificate(t, []string{host}, time.Now().Add(time.Hour))
	if _, err := parseDomainCertificate(host, chain, mismatchedKey); err == nil {
		t.Fatal("accepted a mismatched key")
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
	// A proxied CNAME is hidden, so a new service hostname must not drop a TXT-verified domain.
	moveServicesDomain(t, app, "apps2.example.com")
	if d, _ = app.FindRecordById("domains", d.Id); !domainActive(app, d) {
		t.Fatal("a new service hostname dropped a TXT-verified domain")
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
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
}

// Another service verifies a name the wildcard covers: the upload must stop loading.
