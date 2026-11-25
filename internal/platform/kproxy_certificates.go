package platform

import (
	"context"
	"crypto/cipher"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"angelcloud/backend/internal/platformkey"
	"angelcloud/backend/s3auth"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/caddyserver/certmagic"
	"github.com/libdns/cloudflare"
)

// All CertMagic assets (including accounts and challenges) live in the database.
// A backend is the sole certificate manager; proxies never receive scope keys.
type edgeAssetStorage struct {
	app   core.App
	scope string
}

var edgeAssetLocks sync.Map

func (s edgeAssetStorage) cipher() (cipher.AEAD, error) {
	if s.scope == "platform" {
		return platformkey.AEAD(s.app.DataDir(), "angelcloud/edge-assets/v1")
	}
	ns, err := s.app.FindRecordById("namespaces", s.scope)
	if err != nil {
		return nil, err
	}
	return platformkey.CertificateCipher(s.app.DataDir(), ns.Id, ns.GetString("encryption_key"))
}
func (s edgeAssetStorage) Lock(ctx context.Context, key string) error {
	v, _ := edgeAssetLocks.LoadOrStore(s.scope+":"+key, make(chan struct{}, 1))
	ch := v.(chan struct{})
	select {
	case ch <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s edgeAssetStorage) Unlock(_ context.Context, key string) error {
	v, ok := edgeAssetLocks.Load(s.scope + ":" + key)
	if ok {
		select {
		case <-v.(chan struct{}):
		default:
		}
	}
	return nil
}
func (s edgeAssetStorage) Store(ctx context.Context, key string, value []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	aead, err := s.cipher()
	if err != nil {
		return err
	}
	encrypted, err := platformkey.Seal(aead, value, []byte(s.scope+"/"+key))
	if err != nil {
		return err
	}
	return s.app.RunInTransaction(func(tx core.App) error {
		r, err := tx.FindFirstRecordByFilter("kproxy_assets", "scope={:s} && path={:p}", dbx.Params{"s": s.scope, "p": key})
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err != nil {
			c, e := tx.FindCollectionByNameOrId("kproxy_assets")
			if e != nil {
				return e
			}
			r = core.NewRecord(c)
		}
		r.Set("scope", s.scope)
		r.Set("path", key)
		r.Set("ciphertext", encrypted)
		r.Set("modified", time.Now().UTC().Format(types.DefaultDateLayout))
		r.Set("size", len(value))
		return tx.Save(r)
	})
}
func (s edgeAssetStorage) Load(ctx context.Context, key string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	r, err := s.app.FindFirstRecordByFilter("kproxy_assets", "scope={:s} && path={:p}", dbx.Params{"s": s.scope, "p": key})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fs.ErrNotExist
	}
	if err != nil {
		return nil, err
	}
	aead, err := s.cipher()
	if err != nil {
		return nil, err
	}
	return platformkey.Open(aead, r.GetString("ciphertext"), []byte(s.scope+"/"+key))
}
func (s edgeAssetStorage) rows() ([]*core.Record, error) {
	return s.app.FindRecordsByFilter("kproxy_assets", "scope={:s}", "path", 0, 0, dbx.Params{"s": s.scope})
}
func assetChild(key, prefix string) bool {
	return key == strings.TrimSuffix(prefix, "/") || strings.HasPrefix(key, strings.TrimSuffix(prefix, "/")+"/") || prefix == ""
}
func (s edgeAssetStorage) Delete(ctx context.Context, key string) error {
	rows, err := s.rows()
	if err != nil {
		return err
	}
	return s.app.RunInTransaction(func(tx core.App) error {
		for _, r := range rows {
			if assetChild(r.GetString("path"), key) {
				if err := tx.Delete(r); err != nil {
					return err
				}
			}
		}
		return ctx.Err()
	})
}
func (s edgeAssetStorage) Exists(ctx context.Context, key string) bool {
	_, err := s.Stat(ctx, key)
	return err == nil
}
func (s edgeAssetStorage) List(ctx context.Context, prefix string, recursive bool) ([]string, error) {
	rows, err := s.rows()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, r := range rows {
		key := r.GetString("path")
		if !assetChild(key, prefix) {
			continue
		}
		if !recursive {
			rest := strings.TrimPrefix(strings.TrimPrefix(key, strings.TrimSuffix(prefix, "/")), "/")
			if at := strings.IndexByte(rest, '/'); at >= 0 {
				key = strings.Trim(strings.TrimSuffix(prefix, "/")+"/"+rest[:at], "/")
			}
		}
		seen[key] = true
	}
	out := []string{}
	for key := range seen {
		out = append(out, key)
	}
	sort.Strings(out)
	return out, ctx.Err()
}
func (s edgeAssetStorage) Stat(ctx context.Context, key string) (certmagic.KeyInfo, error) {
	rows, err := s.rows()
	if err != nil {
		return certmagic.KeyInfo{}, err
	}
	for _, r := range rows {
		if r.GetString("path") == key {
			return certmagic.KeyInfo{Key: key, Modified: r.GetDateTime("modified").Time(), Size: int64(r.GetInt("size")), IsTerminal: true}, ctx.Err()
		}
	}
	for _, r := range rows {
		if assetChild(r.GetString("path"), key) {
			return certmagic.KeyInfo{Key: key}, ctx.Err()
		}
	}
	return certmagic.KeyInfo{}, fs.ErrNotExist
}

const cloudflareAPITokenKey = "edge.cloudflare_api_token"

type edgeCertificateManager struct {
	mu      sync.Mutex
	configs map[string]*certmagic.Config
	issuers map[string]*certmagic.ACMEIssuer
	caches  map[*certmagic.Config]*certmagic.Cache
	managed map[*certmagic.Config]map[string]bool
}

func newEdgeCertificateManager() *edgeCertificateManager {
	return &edgeCertificateManager{configs: map[string]*certmagic.Config{}, issuers: map[string]*certmagic.ACMEIssuer{}, caches: map[*certmagic.Config]*certmagic.Cache{}, managed: map[*certmagic.Config]map[string]bool{}}
}
func (m *edgeCertificateManager) config(app core.App, edge *core.Record, scope, host string) (*certmagic.Config, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The platform controls DNS for the path-style S3 endpoint as well as
	// wildcard subjects. Custom domains continue to prove routing via HTTP-01.
	_, _, virtualBucket, storageHost := s3auth.Host(host, configString(app, storageDomainKey))
	dnsChallenge := strings.HasPrefix(host, "*.") || (storageHost && !virtualBucket)
	token := ""
	if dnsChallenge && edge.GetString("dns_provider") != "" {
		token = configString(app, cloudflareAPITokenKey)
		if token == "" {
			return nil, errors.New("Cloudflare API token is not configured in platform_config")
		}
	}
	// Token rotation replaces DNS issuers at the next certificate maintenance pass.
	sum := sha256.Sum256([]byte(edge.GetString("acme_email") + "\x00" + edge.GetString("dns_provider") + "\x00" + configString(app, "edge.acme_ca") + "\x00" + token))
	key := edge.Id + "/" + scope + fmt.Sprintf("/%t/%x", dnsChallenge, sum[:8])
	if cfg := m.configs[key]; cfg != nil {
		return cfg, nil
	}
	var cfg *certmagic.Config
	cache := certmagic.NewCache(certmagic.CacheOptions{GetConfigForCert: func(certmagic.Certificate) (*certmagic.Config, error) { return cfg, nil }})
	cfg = certmagic.New(cache, certmagic.Config{Storage: edgeAssetStorage{app, scope}})
	iss := certmagic.NewACMEIssuer(cfg, certmagic.ACMEIssuer{CA: configString(app, "edge.acme_ca"), Email: edge.GetString("acme_email"), Agreed: true, DisableTLSALPNChallenge: true, ListenHost: "127.0.0.1", AltHTTPPort: 9089})
	// DNS credentials remain on the backend; proxies receive only certificates.
	provider := edge.GetString("dns_provider")
	if dnsChallenge && provider != "" {
		iss.DNS01Solver = &certmagic.DNS01Solver{DNSManager: certmagic.DNSManager{DNSProvider: &cloudflare.Provider{APIToken: token}}}
		iss.DisableHTTPChallenge = true
	}
	cfg.Issuers = []certmagic.Issuer{iss}
	m.configs[key] = cfg
	m.issuers[key] = iss
	m.caches[cfg] = cache
	return cfg, nil
}
func (m *edgeCertificateManager) stop() {
	m.mu.Lock()
	caches := []*certmagic.Cache{}
	for _, cache := range m.caches {
		caches = append(caches, cache)
	}
	m.caches = map[*certmagic.Config]*certmagic.Cache{}
	m.mu.Unlock()
	for _, c := range caches {
		c.Stop()
	}
}

// Stop maintaining names that no longer belong to an active route, and discard
// managers made obsolete by an issuer/provider change. Stored assets remain for
// recovery; their presence alone never authorizes routing or certificate delivery.
func (m *edgeCertificateManager) retain(wanted map[*certmagic.Config]map[string]bool) {
	m.mu.Lock()
	retired := []*certmagic.Cache{}
	for cfg, cache := range m.caches {
		if _, ok := wanted[cfg]; !ok {
			retired = append(retired, cache)
			delete(m.caches, cfg)
			for key, value := range m.configs {
				if value == cfg {
					delete(m.configs, key)
					delete(m.issuers, key)
				}
			}
			continue
		}
		remove := []certmagic.SubjectIssuer{}
		for host := range m.managed[cfg] {
			if !wanted[cfg][host] {
				remove = append(remove, certmagic.SubjectIssuer{Subject: host})
			}
		}
		cache.RemoveManaged(remove)
	}
	m.managed = wanted
	m.mu.Unlock()
	for _, cache := range retired {
		cache.Stop()
	}
}
func certificateScope(app core.App, host string) string {
	if domain := configString(app, "storage.domain"); domain != "" {
		name := strings.TrimPrefix(host, "*.")
		if slug, ok := strings.CutSuffix(name, "."+domain); ok && !strings.Contains(slug, ".") {
			if ns, err := app.FindFirstRecordByData("namespaces", "slug", slug); err == nil {
				return ns.Id
			}
		}
	}

	svc, err := webServiceByHost(app, host, configString(app, "services.domain"))
	if err == nil && svc != nil {
		return svc.GetString("namespace")
	}
	if d, err := app.FindFirstRecordByData("domains", "hostname", host); err == nil {
		if svc, err := app.FindRecordById("services", d.GetString("service")); err == nil {
			return svc.GetString("namespace")
		}
	}
	if strings.HasPrefix(host, "*.") {
		suffix := strings.TrimPrefix(host, "*.")
		for _, domain := range []string{configString(app, "services.domain"), configString(app, "storage.domain")} {
			if slug, ok := strings.CutSuffix(suffix, "."+domain); ok {
				if ns, err := app.FindFirstRecordByData("namespaces", "slug", slug); err == nil {
					return ns.Id
				}
			}
		}
	}
	return "platform"
}

// DNS-capable platform edges issue one wildcard per namespace, matching the
// namespace hostnames, including unknown service names.
func certificateSubject(app core.App, edge *core.Record, host string) string {
	if edge.GetString("dns_provider") != "" {
		if svc, err := webServiceByHost(app, host, configString(app, "services.domain")); err == nil && svc != nil {
			if ns, err := app.FindRecordById("namespaces", svc.GetString("namespace")); err == nil {
				return "*." + ns.GetString("slug") + "." + configString(app, "services.domain")
			}
		}
	}
	return host
}
func managedCertificatePEM(ctx context.Context, app core.App, edge *core.Record, host string) (*edgev1.Certificate, error) {
	host = certificateSubject(app, edge, host)
	scope := certificateScope(app, host)
	storage := edgeAssetStorage{app, scope}
	// Only persisted certificate files are exported; account/challenge keys never leave.
	keys, err := storage.List(ctx, "certificates", true)
	if err != nil {
		return nil, err
	}
	safe := certmagic.StorageKeys.Safe(host)
	for _, key := range keys {
		if strings.HasSuffix(key, "/"+safe+".crt") {
			chain, err := storage.Load(ctx, key)
			if err != nil {
				return nil, err
			}
			private, err := storage.Load(ctx, strings.TrimSuffix(key, ".crt")+".key")
			if err != nil {
				return nil, err
			}
			block, _ := pem.Decode(chain)
			if block == nil {
				continue
			}
			cert, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, err
			}
			if cert.NotAfter.Before(time.Now()) {
				continue
			}
			return &edgev1.Certificate{Names: []string{host}, CertificatePem: string(chain), PrivateKeyPem: string(private)}, nil
		}
	}
	return nil, nil
}
func appendKproxyCertificates(app core.App, edge *core.Record, snap *edgev1.Snapshot) error {
	if edge.GetString("certificate_file") != "" && edge.GetString("private_key_file") != "" {
		storage := edgeAssetStorage{app, "platform"}
		path := "imported/" + edge.Id
		chain, err := storage.Load(context.Background(), path+".crt")
		var key []byte
		if errors.Is(err, fs.ErrNotExist) {
			chain, err = os.ReadFile(edge.GetString("certificate_file"))
			if err != nil {
				return err
			}
			key, err = os.ReadFile(edge.GetString("private_key_file"))
			if err != nil {
				return err
			}
			if _, err = tls.X509KeyPair(chain, key); err != nil {
				return err
			}
			if err = storage.Store(context.Background(), path+".key", key); err != nil {
				return err
			}
			if err = storage.Store(context.Background(), path+".crt", chain); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else {
			key, err = storage.Load(context.Background(), path+".key")
			if err != nil {
				return err
			}
		}
		block, _ := pem.Decode(chain)
		if block == nil {
			return fmt.Errorf("invalid platform certificate")
		}
		leaf, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return err
		}
		snap.Certificates = append(snap.Certificates, &edgev1.Certificate{Names: leaf.DNSNames, CertificatePem: string(chain), PrivateKeyPem: string(key)})
	}

	covered := map[string]bool{}
	for _, cert := range snap.Certificates {
		for _, name := range cert.Names {
			covered[name] = true
		}
	}
	for _, r := range append(append([]*edgev1.Route(nil), snap.Routes...), &edgev1.Route{Hosts: storageCertificateHosts(snap)}) {
		for _, host := range r.Hosts {
			subject := certificateSubject(app, edge, host)
			if covered[host] || covered[subject] {
				continue
			}
			covered[subject] = true
			covered[host] = true
			cert, err := managedCertificatePEM(context.Background(), app, edge, host)
			if err != nil {
				return err
			}
			if cert != nil {
				snap.Certificates = append(snap.Certificates, cert)
			}
		}
	}
	return nil
}

// The Async-named lower-level methods run non-interactively with retries in
// the calling goroutine. The worker's context bounds each issuance/renewal job.
func manageEdgeCertificate(ctx context.Context, cfg *certmagic.Config, host string) error {
	if err := cfg.ObtainCertAsync(ctx, host); err != nil {
		return err
	}
	cert, err := cfg.CacheManagedCertificate(ctx, host)
	if err != nil {
		return err
	}
	if cert.NeedsRenewal(cfg) {
		if err = cfg.RenewCertAsync(ctx, host, false); err != nil {
			return err
		}
		_, err = cfg.CacheManagedCertificate(ctx, host)
	}
	return err
}
func (p *Platform) runEdgeCertificates(ctx context.Context) {
	defer p.edgeCertificates.stop()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for ctx.Err() == nil {
		wanted := map[*certmagic.Config]map[string]bool{}
		edges, err := p.app.FindAllRecords("edges")
		if err != nil {
			p.app.Logger().Error("listing edges for certificate management", "error", err)
		}
		if err == nil {
			for _, edge := range edges {
				if len(edge.GetString("token_hash")) != 64 {
					continue
				}
				snap, err := renderKproxySnapshot(p.app, edge)
				if err != nil {
					continue
				}
				snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: storageCertificateHosts(snap)})
				uploaded := map[string]bool{}
				domains, _ := p.app.FindAllRecords("domains")
				for _, d := range domains {
					if d.GetString("certificate_mode") == "uploaded" {
						uploaded[d.GetString("hostname")] = true
					}
				}
				seen := map[string]bool{}
				for _, r := range snap.Routes {
					for _, host := range r.Hosts {
						if uploaded[host] {
							continue
						}
						host = certificateSubject(p.app, edge, host)
						// certificate_file only imports the platform certificate. A new
						// namespace still needs its own wildcard or hostname certificate.
						if seen[host] || uploaded[host] {
							continue
						}
						seen[host] = true
						cfg, err := p.edgeCertificates.config(p.app, edge, certificateScope(p.app, host), host)
						if err != nil {
							p.app.Logger().Error("configuring kproxy certificates", "edge", edge.Id, "error", err)
							continue
						}
						// Non-public development names never cause public CA requests.
						if !certmagic.SubjectQualifiesForPublicCert(host) {
							continue
						}
						if wanted[cfg] == nil {
							wanted[cfg] = map[string]bool{}
						}
						wanted[cfg][host] = true
						issueCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
						err = manageEdgeCertificate(issueCtx, cfg, host)
						cancel()
						if err != nil {
							p.app.Logger().Warn("managing kproxy certificate", "hostname", host, "error", err)
						}
					}
				}
			}
		}
		if err == nil {
			p.edgeCertificates.retain(wanted)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func storageCertificateHosts(snap *edgev1.Snapshot) []string {
	seen := map[string]bool{}
	var names []string
	for _, bucket := range snap.StorageBuckets {
		host := bucket.NamespaceSlug + "." + snap.StorageDomain
		for _, name := range []string{host, "*." + host} {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}
