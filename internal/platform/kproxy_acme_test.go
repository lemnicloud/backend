package platform

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"github.com/caddyserver/certmagic"
	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
	"github.com/mholt/acmez/v3/acme"
)

// Pebble in always-valid mode does not need published challenge records.
type localDNSSolver struct{}

func (localDNSSolver) Present(context.Context, acme.Challenge) error { return nil }
func (localDNSSolver) CleanUp(context.Context, acme.Challenge) error { return nil }

// Exercise a real ACME order against a private in-process CA. The test CA
// accepts validation without public DNS; no public issuer is contacted.
func TestKproxyACMEPersistsEncryptedCertificateAndAccount(t *testing.T) {
	t.Setenv("PEBBLE_VA_ALWAYS_VALID", "1")
	t.Setenv("PEBBLE_VA_NOSLEEP", "1")
	t.Setenv("PEBBLE_WFE_NONCEREJECT", "0")
	logger := log.New(io.Discard, "", 0)
	database := db.NewMemoryStore()
	authority := ca.New(logger, database, "", "ecdsa", 0, 1, map[string]ca.Profile{"default": {Description: "test", ValidityPeriod: 90 * 24 * 3600}})
	validation := va.New(logger, 80, 443, false, "", database)
	front := wfe.New(logger, database, validation, authority, nil, false, false, 0, 0)
	server := httptest.NewTLSServer(front.Handler())
	defer server.Close()
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	host := serviceHost(svc.GetString("name"), ns.GetString("slug"), "apps.example.com")
	manager := newEdgeCertificateManager()
	defer manager.stop()
	cfg, err := manager.config(app, edge, ns.Id, false)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	_, port, _ := net.SplitHostPort(freeAddress(t))
	httpPort, _ := strconv.Atoi(port)
	issuer := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: server.URL + "/dir", TestCA: server.URL + "/dir", Agreed: true, TrustedRoots: roots, DisableTLSALPNChallenge: true, ListenHost: "127.0.0.1", AltHTTPPort: httpPort})
	cfg.Issuers = []certmagic.Issuer{issuer}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err = manageEdgeCertificate(ctx, cfg, host); err != nil {
		t.Fatal("ACME issuance", err)
	}
	material, err := loadManagedCertificate(ctx, app, certificateNeed{subject: host, scope: ns.Id})
	if err != nil || material == nil {
		t.Fatal("issued certificate not exportable", err)
	}
	if _, err = tls.X509KeyPair([]byte(material.CertificatePem), []byte(material.PrivateKeyPem)); err != nil {
		t.Fatal("issued pair", err)
	}
	storage := edgeAssetStorage{app, ns.Id}
	rows, err := storage.rows()
	if err != nil {
		t.Fatal(err)
	}
	account := false
	for _, row := range rows {
		path := row.GetString("path")
		if strings.Contains(path, "/users/") {
			account = true
		}
		if strings.Contains(row.GetString("ciphertext"), "PRIVATE KEY") || strings.Contains(row.GetString("ciphertext"), "BEGIN CERTIFICATE") {
			t.Fatal("plaintext TLS asset")
		}
	}
	if !account {
		t.Fatal("ACME account was not persisted")
	}
	// The background worker must enumerate edges and retain their managed names.
	// An empty HashExp used to produce invalid SQL and silently skip every edge.
	workerCtx, stopWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	p := &Platform{app: app, edgeCertificates: manager}
	go func() {
		defer close(workerDone)
		p.runEdgeCertificates(workerCtx)
	}()
	defer func() { stopWorker(); <-workerDone }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		manager.mu.Lock()
		seen := manager.warned["no-dns|"+edge.Id]
		managed := len(manager.managed[cfg])
		manager.mu.Unlock()
		if seen {
			if managed != 0 {
				t.Fatal("a platform name was managed with HTTP-01")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("certificate worker did not reach the edge's service wildcard")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The resulting certificate is recoverable solely from database storage.
	cache := certmagic.NewCache(certmagic.CacheOptions{GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil }})
	defer cache.Stop()
	recovered := certmagic.New(cache, certmagic.Config{Storage: storage, Issuers: cfg.Issuers})
	if _, err = recovered.CacheManagedCertificate(ctx, host); err != nil {
		t.Fatal("recovering issued certificate", err)
	}

	stopWorker()
	<-workerDone
	storageManager := newEdgeCertificateManager()
	defer storageManager.stop()
	setConfig(t, app, storageDomainKey, "storage.example.com")
	endpoint := ns.GetString("slug") + ".storage.example.com"
	// S3 certificates are DNS-01 only. The issuer below replaces Cloudflare with a local solver.
	edge.Set("dns_provider", "cloudflare")
	setConfig(t, app, cloudflareAPITokenKey, "test-token")
	storageCfg, err := storageManager.config(app, edge, ns.Id, true)
	if err != nil {
		t.Fatal(err)
	}
	storageCfg.Issuers = []certmagic.Issuer{certmagic.NewACMEIssuer(storageCfg, certmagic.ACMEIssuer{
		CA: server.URL + "/dir", TestCA: server.URL + "/dir", Agreed: true, TrustedRoots: roots,
		DNS01Solver: localDNSSolver{}, DisableHTTPChallenge: true, DisableTLSALPNChallenge: true,
	})}
	if err := manageStorageCertificate(ctx, storageCfg, endpoint); err != nil {
		t.Fatal("combined S3 certificate issuance", err)
	}
	material, leaf, err := loadStorageCertificate(ctx, storage, endpoint)
	if err != nil || leaf == nil || !slices.Equal(material.Names, []string{endpoint, "*." + endpoint}) {
		t.Fatal("recovering the two-name S3 certificate", err)
	}
	if err := manageStorageCertificate(ctx, storageCfg, endpoint); err != nil {
		t.Fatal("reusing the live S3 certificate", err)
	}
	_, reusedLeaf, err := loadStorageCertificate(ctx, storage, endpoint)
	if err != nil || reusedLeaf == nil || reusedLeaf.SerialNumber.Cmp(leaf.SerialNumber) != 0 {
		t.Fatal("still-valid S3 certificate was reissued", err)
	}
	// Two S3 volumes in the namespace share its one S3 certificate.
	setConfig(t, app, "storage.direct_namespaces", []string{ns.Id})
	for _, name := range []string{"first", "second"} {
		s3TestVolume(t, app, svc, name, true)
	}
	snap := &edgev1.Snapshot{}
	if err := appendKproxyCertificates(app, edge, snap); err != nil {
		t.Fatal(err)
	}
	shared := 0
	for _, c := range snap.Certificates {
		if c.CertificatePem == material.CertificatePem {
			shared++
		}
		if slices.Contains(c.Names, "first."+endpoint) || slices.Contains(c.Names, "second."+endpoint) {
			t.Fatal("bucket hosts must use the namespace's S3 certificate")
		}
	}
	if shared != 1 {
		t.Fatal("edge must get one shared S3 certificate for the namespace")
	}
}
