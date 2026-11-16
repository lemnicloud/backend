package platform

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log"
	"net"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
	"github.com/letsencrypt/pebble/v2/ca"
	"github.com/letsencrypt/pebble/v2/db"
	"github.com/letsencrypt/pebble/v2/va"
	"github.com/letsencrypt/pebble/v2/wfe"
)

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
	cfg, err := manager.config(app, edge, ns.Id, host)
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
	material, err := managedCertificatePEM(ctx, app, edge, host)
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
		managed := manager.managed[cfg][host]
		manager.mu.Unlock()
		if managed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("certificate worker did not manage the edge's service hostname")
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
}
