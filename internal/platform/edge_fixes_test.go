package platform

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// selfSigned returns a certificate for host with the given key, and the key as PEM.
func selfSigned(t *testing.T, host string, key crypto.Signer) (string, string) {
	t.Helper()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))
}

// K1: an upload the edge can't load is refused with a reason.
func TestUploadRefusesKeysTheEdgeCantLoad(t *testing.T) {
	host := "app.customer.com"
	p521, _ := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
	p256, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rsa1024, _ := rsa.GenerateKey(rand.Reader, 1024)
	rsa2048, _ := rsa.GenerateKey(rand.Reader, 2048)
	_, ed, _ := ed25519.GenerateKey(rand.Reader)
	for _, c := range []struct {
		name string
		key  crypto.Signer
		ok   bool
	}{{"P-521", p521, false}, {"RSA 1024", rsa1024, false}, {"P-256", p256, true}, {"RSA 2048", rsa2048, true}, {"Ed25519", ed, true}} {
		chain, key := selfSigned(t, host, c.key)
		_, err := parseDomainCertificate(host, chain, key)
		if (err == nil) != c.ok {
			t.Fatalf("%s: accepted=%v, want %v (%v)", c.name, err == nil, c.ok, err)
		}
	}
}

func TestKproxyAssetServed(t *testing.T) {
	for path, want := range map[string]bool{
		"certificates/acme/wildcard_.a.example.com/wildcard_.a.example.com.crt":  true,
		"certificates/acme/wildcard_.a.example.com/wildcard_.a.example.com.key":  true,
		"certificates/acme/wildcard_.a.example.com/wildcard_.a.example.com.json": false,
		"storage-certificates/a.s3.example.com.json":                             true,
		"imported/edge1.crt":                                                     true,
		"acme/acme-v02/users/ops/ops.json":                                       false,
		"locks/issue_cert_a.example.com.lock":                                    false,
	} {
		if kproxyAssetServed(path) != want {
			t.Errorf("%s: want %v", path, want)
		}
	}
}

// K1 and the inefficiency fix: protocol 2 sends certificates by hash, the edge fetches
// them, and Report checks the revision the stream sent without rendering again.
func TestKproxyProtocol2CertificatesByHash(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	edge.Set("dns_provider", "cloudflare")
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	subject := "*." + ns.GetString("slug") + ".apps.example.com"
	chain, key := testCertificate(t, []string{subject}, time.Now().Add(time.Hour))
	storage := edgeAssetStorage{app, ns.Id}
	base := "certificates/test/wildcard_." + ns.GetString("slug") + ".apps.example.com/wildcard_." + ns.GetString("slug") + ".apps.example.com"
	for ext, value := range map[string]string{".crt": chain, ".key": key} {
		if err := storage.Store(context.Background(), base+ext, []byte(value)); err != nil {
			t.Fatal(err)
		}
	}
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	var hash string
	for _, c := range snap.Certificates {
		if len(c.Names) == 1 && c.Names[0] == subject {
			hash = c.Sha256
		}
	}
	if len(hash) != 64 || hash != certificateHash(&edgev1.Certificate{CertificatePem: chain, PrivateKeyPem: key}) {
		t.Fatalf("certificate hash %q", hash)
	}
	stripped := withoutCertificatePEM(snap)
	for _, c := range stripped.Certificates {
		if c.CertificatePem != "" || c.PrivateKeyPem != "" || c.Sha256 == "" {
			t.Fatal("protocol 2 snapshot carries certificate material")
		}
	}
	if snap.Certificates[0].PrivateKeyPem == "" {
		t.Fatal("stripping changed the rendered snapshot")
	}

	p := &Platform{app: app}
	server := &edgeServer{p: p}
	p.rememberSent(edge.Id, snap)
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+strings.Repeat("test-token-", 4)))
	got, err := server.GetCertificates(ctx, &edgev1.CertificatesRequest{EdgeId: edge.Id, Sha256: []string{hash, strings.Repeat("0", 64)}})
	if err != nil || len(got.Certificates) != 1 || got.Certificates[0].PrivateKeyPem != key || got.Certificates[0].CertificatePem != chain {
		t.Fatalf("fetch by hash: %v", err)
	}
	if _, err := server.GetCertificates(ctx, &edgev1.CertificatesRequest{EdgeId: edge.Id, Sha256: []string{"not-a-hash"}}); status.Code(err) != codes.InvalidArgument {
		t.Fatal("invalid hash accepted", err)
	}
	if _, err := server.GetCertificates(context.Background(), &edgev1.CertificatesRequest{EdgeId: edge.Id, Sha256: []string{hash}}); status.Code(err) != codes.Unauthenticated {
		t.Fatal("unauthenticated fetch", err)
	}

	if _, err := server.Report(ctx, &edgev1.ReportRequest{EdgeId: edge.Id, Revision: strings.Repeat("f", 64)}); status.Code(err) != codes.FailedPrecondition {
		t.Fatal("stale revision accepted", err)
	}
	if _, err := server.Report(ctx, &edgev1.ReportRequest{EdgeId: edge.Id, Revision: snap.Revision, SkippedCertificates: []string{"bad.customer.com", "<script>"}}); err != nil {
		t.Fatal(err)
	}
	edge, _ = app.FindRecordById("edges", edge.Id)
	if edge.GetString("applied_config") != snap.Revision || edge.GetString("last_error") != "Certificates not loaded: bad.customer.com" {
		t.Fatalf("report recorded %q / %q", edge.GetString("applied_config"), edge.GetString("last_error"))
	}
}

// The collector's batch endpoint answers each record and stores a resent one once.
func TestStorageActivityBatch(t *testing.T) {
	app, ns, _, volume, secret := directStorageFixture(t)
	edge := kproxyEdge(t, app)
	p := &Platform{app: app}
	record := func(id string) storageActivity {
		return storageActivity{RequestID: strings.Repeat(id, 32), NamespaceID: ns.Id, VolumeID: volume.Id, AccessKeyID: secret.GetString("access_key_id"), Action: "s3.object_written", Key: "k", AcceptedUnixMs: time.Now().UnixMilli()}
	}
	bad := record("c")
	bad.Action = "s3.unknown"
	call := func(records ...any) (int, []int) {
		raw, _ := json.Marshal(map[string]any{"records": records})
		r := httptest.NewRequest("POST", "/internal/storage/activity/batch", strings.NewReader(string(raw)))
		r.Header.Set("Authorization", "Bearer "+strings.Repeat("test-token-", 4))
		r.Header.Set("X-Edge-Id", edge.Id)
		w := httptest.NewRecorder()
		if err := p.ingestStorageActivityBatch(&core.RequestEvent{App: app, Event: router.Event{Request: r, Response: w}}); err != nil {
			return 0, nil
		}
		var out struct {
			Statuses []int `json:"statuses"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &out)
		return w.Code, out.Statuses
	}
	for i := 0; i < 2; i++ {
		code, statuses := call(record("a"), record("b"), bad)
		if code != 200 || len(statuses) != 3 || statuses[0] != 204 || statuses[1] != 204 || statuses[2] != 400 {
			t.Fatalf("batch %d: %d %v", i, code, statuses)
		}
	}
	rows, err := app.FindAllRecords("activity_events")
	if err != nil || len(rows) != 2 {
		t.Fatalf("stored %d records, want 2: %v", len(rows), err)
	}
	if code, _ := call(); code != 0 {
		t.Fatal("an empty batch was accepted")
	}
}
