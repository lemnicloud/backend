package platform

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"

	"angelcloud/backend/internal/migrations"
)

const domainProbePath = "/.well-known/angelbase/domain"
const domainDNSGrace = 24 * time.Hour
const maxNamespaceDomains = 100

func normalizeCustomHostname(raw string) (string, error) {
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), "."))
	if err != nil || len(host) > 253 || net.ParseIP(host) != nil {
		return "", errors.New("Enter a domain such as example.com or app.example.com, without a URL, port, or wildcard.")
	}
	for _, label := range strings.Split(host, ".") {
		if !migrations.DNSLabelRe.MatchString(label) {
			return "", errors.New("Enter a valid DNS hostname without a URL, port, or wildcard.")
		}
	}
	// A registrable domain or a name under one. A public suffix like co.uk is no one's.
	_, err = publicsuffix.EffectiveTLDPlusOne(host)
	suffix, icann := publicsuffix.PublicSuffix(host)
	if err != nil || !icann || suffix == host {
		return "", errors.New("Use a domain you registered, such as example.com or app.example.com.")
	}
	return host, nil
}

// isApexHostname says whether host is a root domain, like example.com, rather than a name
// under one. A root can't hold a CNAME, so it's verified with TXT.
func isApexHostname(host string) bool {
	base, err := publicsuffix.EffectiveTLDPlusOne(host)
	return err == nil && base == host
}

func customHostnameAllowed(app core.App, host string) bool {
	return newDomainLookup(app).hostnameAllowed(host)
}

func domainTarget(app core.App, svc *core.Record) string {
	return newDomainLookup(app).target(svc)
}

func domainActive(app core.App, d *core.Record) bool {
	return newDomainLookup(app).active(d)
}

// domainLookup answers questions about custom domains, reading each config value and record
// once. It lives for one pass over the domains, so it never outlasts a change.
type domainLookup struct {
	app        core.App
	configRead bool
	regions    []string
	console    string
	monitoring string
	services   map[string]*core.Record
	namespaces map[string]*core.Record
	domains    []*core.Record
}

func newDomainLookup(app core.App) *domainLookup {
	return &domainLookup{app: app, services: map[string]*core.Record{}, namespaces: map[string]*core.Record{}}
}

func (l *domainLookup) readConfig() {
	if l.configRead {
		return
	}
	l.configRead = true
	clean := func(s string) string { return strings.ToLower(strings.TrimSuffix(s, ".")) }
	l.regions = regionDomains(l.app)
	l.console = clean(configString(l.app, "console.host"))
	l.monitoring = clean(publicURLHost(configString(l.app, "monitoring.public_url")))
}

// publicURLHost is the hostname of a URL that may leave out its scheme.
func publicURLHost(raw string) string {
	if raw == "" {
		return ""
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// platformHosts are the names users' certificates and domains must stay off: every region's
// service and S3 domains, the console and monitoring.
func (l *domainLookup) platformHosts() []string {
	l.readConfig()
	return append([]string{l.console, l.monitoring}, l.regions...)
}

func (l *domainLookup) hostnameAllowed(host string) bool {
	for _, root := range l.platformHosts() {
		if root != "" && (host == root || strings.HasSuffix(host, "."+root)) {
			return false
		}
	}
	return true
}

func (l *domainLookup) service(id string) *core.Record {
	if r, ok := l.services[id]; ok {
		return r
	}
	r, err := l.app.FindRecordById("services", id)
	if err != nil {
		r = nil
	}
	l.services[id] = r
	return r
}

func (l *domainLookup) namespace(id string) *core.Record {
	if r, ok := l.namespaces[id]; ok {
		return r
	}
	r, err := l.app.FindRecordById("namespaces", id)
	if err != nil {
		r = nil
	}
	l.namespaces[id] = r
	return r
}

func (l *domainLookup) target(svc *core.Record) string {
	if svc == nil || svc.GetString("type") != "web" {
		return ""
	}
	ns := l.namespace(svc.GetString("namespace"))
	if ns == nil {
		return ""
	}
	domain := serviceDomain(l.app, svc)
	if domain == "" {
		return ""
	}
	return serviceHost(svc.GetString("name"), ns.GetString("slug"), domain)
}

func (l *domainLookup) active(d *core.Record) bool {
	if d.GetDateTime("verified_at").IsZero() || !l.hostnameAllowed(d.GetString("hostname")) {
		return false
	}
	svc := l.service(d.GetString("service"))
	if svc == nil || svc.GetString("namespace") != d.GetString("namespace") {
		return false
	}
	target := l.target(svc)
	if target == "" {
		return false
	}
	// A TXT token proves ownership on its own; the service hostname may change later.
	if d.GetString("verification_method") == "txt" {
		return true
	}
	return d.GetString("verified_target") == target
}

func (l *domainLookup) allDomains() ([]*core.Record, error) {
	if l.domains != nil {
		return l.domains, nil
	}
	domains, err := l.app.FindAllRecords("domains")
	if err != nil {
		return nil, err
	}
	l.domains = domains
	return domains, nil
}

func domainService(e *core.RequestEvent, role string) (*core.Record, error) {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return nil, e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || e.Auth == nil || !canAccess(e.App, e.Auth, ns, role) {
		return nil, e.NotFoundError("Service not found.", nil)
	}
	return svc, nil
}

func (p *Platform) createDomain(e *core.RequestEvent) error {
	svc, err := domainService(e, "admins")
	if err != nil {
		return err
	}
	if configString(e.App, "edge.tls_ask_url") == "" {
		return e.BadRequestError("An operator must configure edge.tls_ask_url before custom domains can be added.", nil)
	}
	target := domainTarget(e.App, svc)
	if target == "" {
		return e.BadRequestError("Custom domains require a web service with a platform hostname.", nil)
	}
	var body struct {
		Hostname string `json:"hostname"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Enter a hostname.", err)
	}
	host, err := normalizeCustomHostname(body.Hostname)
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if !customHostnameAllowed(e.App, host) {
		return e.BadRequestError("This hostname is reserved for the platform.", nil)
	}
	// A root domain points here through CNAME flattening, which hides the CNAME, so its
	// ownership is proved with TXT.
	apex := isApexHostname(host)
	method := "cname"
	if apex {
		method = "txt"
	}
	var result *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		current, err := tx.FindRecordById("services", svc.Id)
		if err != nil {
			return err
		}
		if domainTarget(tx, current) != target {
			return e.BadRequestError("The service hostname changed. Refresh and try again.", nil)
		}
		claim, err := tx.FindFirstRecordByData("domain_targets", "hostname", target)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if claim != nil && claim.GetString("service_id") != svc.Id {
			return e.BadRequestError("This service hostname was previously used for custom domains by another service. Rename this service before adding domains.", nil)
		}
		if claim == nil {
			if _, err := newRecord(tx, "domain_targets", map[string]any{"hostname": target, "service_id": svc.Id}); err != nil {
				return err
			}
		}
		existing, err := tx.FindFirstRecordByData("domains", "hostname", host)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if existing != nil {
			if !existing.GetDateTime("expires_at").IsZero() && existing.GetDateTime("expires_at").Time().Before(time.Now()) {
				if err := tx.Delete(existing); err != nil {
					return err
				}
			} else {
				return e.BadRequestError("This hostname already has a domain binding.", nil)
			}
		}
		count, err := tx.CountRecords("domains", dbx.HashExp{"service": svc.Id})
		if err != nil {
			return err
		}
		if count >= 20 {
			return e.BadRequestError("A service can have up to 20 custom domains.", nil)
		}
		inNamespace, err := tx.CountRecords("domains", dbx.HashExp{"namespace": svc.GetString("namespace")})
		if err != nil {
			return err
		}
		if inNamespace >= maxNamespaceDomains {
			return e.BadRequestError(fmt.Sprintf("A namespace can have up to %d custom domains.", maxNamespaceDomains), nil)
		}
		result, err = newRecord(tx, "domains", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "hostname": host, "apex": apex, "status": "pending", "verification_method": method, "verification_token": rand.Text(), "certificate_mode": "automatic", "expires_at": types.NowDateTime().Add(7 * 24 * time.Hour)})
		return err
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusCreated, result)
}

func (p *Platform) deleteDomain(e *core.RequestEvent) error {
	svc, err := domainService(e, "admins")
	if err != nil {
		return err
	}
	d, err := e.App.FindRecordById("domains", e.Request.PathValue("domain"))
	if err != nil || d.GetString("service") != svc.Id {
		return e.NotFoundError("Domain not found.", nil)
	}
	if err := e.App.Delete(d); err != nil {
		return err
	}
	return e.NoContent(http.StatusNoContent)
}

func (p *Platform) checkDomain(e *core.RequestEvent) error {
	svc, err := domainService(e, "admins")
	if err != nil {
		return err
	}
	d, err := e.App.FindRecordById("domains", e.Request.PathValue("domain"))
	if err != nil || d.GetString("service") != svc.Id {
		return e.NotFoundError("Domain not found.", nil)
	}
	// Reject obvious cooldown retries before DNS, then claim atomically at commit.
	if checked := d.GetDateTime("last_checked_at"); !checked.IsZero() && time.Since(checked.Time()) < 30*time.Second {
		return e.TooManyRequestsError("Wait 30 seconds before checking this domain again.", nil)
	}
	result, err := lookupDomain(e.Request.Context(), e.App, d.Id)
	if err != nil {
		return err
	}
	return activityTransaction(e, func() error {
		// Namespace access and child ownership may change during network I/O.
		if _, err := domainService(e, "admins"); err != nil {
			return err
		}
		fresh, err := e.App.FindRecordById("domains", d.Id)
		if err != nil || fresh.GetString("service") != svc.Id {
			return e.NotFoundError("Domain not found.", nil)
		}
		// Only one concurrent result may claim the cooldown and commit verification.
		claim, err := e.App.DB().NewQuery("UPDATE domains SET last_checked_at={:now} WHERE id={:id} AND (last_checked_at='' OR last_checked_at < {:cutoff})").Bind(dbx.Params{"now": types.NowDateTime().String(), "id": d.Id, "cutoff": time.Now().Add(-30 * time.Second).UTC().Format(types.DefaultDateLayout)}).Execute()
		if err != nil {
			return err
		}
		affected, _ := claim.RowsAffected()
		if affected == 0 {
			return e.TooManyRequestsError("Wait 30 seconds before checking this domain again.", nil)
		}
		if err := result.save(e.App); err != nil {
			return err
		}
		d, err = e.App.FindRecordById("domains", d.Id)
		if err != nil {
			return err
		}
		return e.JSON(http.StatusOK, d)
	})
}

// DNS lookups never reserve the database writer. Persistence checks that the
// verification method, token, and service hostname still match the lookup.
type domainVerification struct {
	id, target, method, token string
	matches                   bool
	lookupErr                 error
}

func (v *domainVerification) save(app core.App) error {
	return saveDomainVerification(app, v.id, v.target, v.method, v.token, v.matches, v.lookupErr, time.Now())
}

func verifyDomain(ctx context.Context, app core.App, id string) error {
	result, err := lookupDomain(ctx, app, id)
	if err != nil {
		return err
	}
	return result.save(app)
}

func lookupDomain(ctx context.Context, app core.App, id string) (*domainVerification, error) {
	d, err := app.FindRecordById("domains", id)
	if err != nil {
		return nil, err
	}
	svc, err := app.FindRecordById("services", d.GetString("service"))
	if err != nil {
		return nil, err
	}
	result := &domainVerification{id: id, target: domainTarget(app, svc), method: cmp.Or(d.GetString("verification_method"), "cname")}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if result.method == "txt" {
		result.token = d.GetString("verification_token")
		values, err := net.DefaultResolver.LookupTXT(ctx, "_angelbase."+d.GetString("hostname"))
		result.matches, result.lookupErr = result.token != "" && slices.Contains(values, result.token), err
	} else {
		cname, err := net.DefaultResolver.LookupCNAME(ctx, d.GetString("hostname"))
		result.matches, result.lookupErr = strings.TrimSuffix(strings.ToLower(cname), ".") == strings.ToLower(result.target), err
	}
	if errors.Is(result.lookupErr, context.Canceled) {
		return nil, result.lookupErr
	}
	return result, nil
}

func saveDomainDNS(app core.App, id, target, cname string, lookupErr error, now time.Time) error {
	return saveDomainVerification(app, id, target, "cname", "", cname == strings.ToLower(target), lookupErr, now)
}

func saveDomainTXT(app core.App, id, target, token string, values []string, lookupErr error, now time.Time) error {
	return saveDomainVerification(app, id, target, "txt", token, token != "" && slices.Contains(values, token), lookupErr, now)
}

func saveDomainVerification(app core.App, id, target, method, token string, matches bool, lookupErr error, now time.Time) error {
	return app.RunInTransaction(func(tx core.App) error {
		d, err := tx.FindRecordById("domains", id)
		if err != nil {
			return err
		}
		svc, err := tx.FindRecordById("services", d.GetString("service"))
		if err != nil {
			return err
		}
		// Obsolete in-flight result: the method, token or service hostname changed meanwhile.
		if cmp.Or(d.GetString("verification_method"), "cname") != method || d.GetString("verification_token") != token && method == "txt" {
			return nil
		}
		if target == "" || domainTarget(tx, svc) != target {
			return nil
		}
		d.Set("last_checked_at", now.UTC().Format(types.DefaultDateLayout))
		if lookupErr == nil && matches && customHostnameAllowed(tx, d.GetString("hostname")) {
			if method == "cname" {
				claim, err := tx.FindFirstRecordByData("domain_targets", "hostname", target)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return err
				}
				if claim != nil && claim.GetString("service_id") != svc.Id {
					d.Set("status", "attention")
					d.Set("verified_at", "")
					d.Set("verified_target", "")
					d.Set("last_error", "This service hostname was previously used for custom domains by another service. Rename this service before verifying domains.")
					return tx.Save(d)
				}
				if claim == nil {
					if _, err := newRecord(tx, "domain_targets", map[string]any{"hostname": target, "service_id": svc.Id}); err != nil {
						return err
					}
				}
			}
			if !domainActive(tx, d) || d.GetString("status") != "ready" {
				d.Set("status", "configuring")
			}
			d.Set("expires_at", "")
			d.Set("verified_at", now.UTC().Format(types.DefaultDateLayout))
			d.Set("verified_target", target)
			d.Set("dns_failed_since", "")
			d.Set("last_error", "")
		} else {
			if d.GetDateTime("dns_failed_since").IsZero() {
				d.Set("dns_failed_since", now.UTC().Format(types.DefaultDateLayout))
			}
			d.Set("status", "attention")
			switch {
			case lookupErr != nil:
				d.Set("last_error", "DNS lookup failed. Check the verification record and try again.")
			case method == "txt":
				d.Set("last_error", "Set the TXT record at _angelbase."+d.GetString("hostname")+" to this domain's token. DNS changes may take time to propagate.")
			default:
				d.Set("last_error", "Set a DNS-only CNAME to "+target+". DNS changes may take time to propagate.")
			}
			if !domainActive(tx, d) || now.Sub(d.GetDateTime("dns_failed_since").Time()) >= domainDNSGrace {
				d.Set("verified_at", "")
				d.Set("verified_target", "")
			}
		}
		return tx.Save(d)
	})
}

// Invalidation is transactional with the rename/type change; render and ask also
// check the current target so no stale verification can authorize a changed service.
func (p *Platform) bindDomains() {
	p.app.OnRecordUpdate("services", "namespaces", "regions").BindFunc(func(e *core.RecordEvent) error {
		changed := false
		switch e.Record.Collection().Name {
		case "services":
			// A new tier in another region gives the service another hostname.
			changed = fieldsChanged(e.Record, "name", "namespace", "type") ||
				(fieldsChanged(e.Record, "tier") && tierRegionID(e.App, e.Record.GetString("tier")) != tierRegionID(e.App, e.Record.Original().GetString("tier")))
		case "namespaces":
			changed = fieldsChanged(e.Record, "slug")
		case "regions":
			changed = fieldsChanged(e.Record, "services_domain")
		}
		if !changed {
			return e.Next()
		}
		return e.App.RunInTransaction(func(tx core.App) error {
			e.App = tx
			if err := e.Next(); err != nil {
				return err
			}
			field := "service"
			if e.Record.Collection().Name == "namespaces" {
				field = "namespace"
			}
			// A region's services domain changes the hostname of every service in it. An empty
			// HashExp builds an invalid WHERE (), so all domains are read without one.
			var filters []dbx.Expression
			if e.Record.Collection().Name != "regions" {
				filters = append(filters, dbx.HashExp{field: e.Record.Id})
			}
			domains, err := tx.FindAllRecords("domains", filters...)
			if err != nil {
				return err
			}
			for _, d := range domains {
				if e.Record.Collection().Name == "regions" {
					svc, err := tx.FindRecordById("services", d.GetString("service"))
					if err != nil || serviceRegionID(tx, svc) != e.Record.Id {
						continue
					}
				}
				if d.GetString("verification_method") == "txt" && domainActive(tx, d) {
					continue
				}
				d.Set("verified_at", "")
				d.Set("verified_target", "")
				d.Set("status", "pending")
				d.Set("last_checked_at", "")
				d.Set("https_checked_at", "")
				d.Set("dns_failed_since", "")
				d.Set("last_error", "The service hostname changed. Update the CNAME and check DNS again.")
				if err := tx.Save(d); err != nil {
					return err
				}
			}
			return nil
		})
	})
}

func (p *Platform) runDomainChecks(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		p.recheckDomains(ctx)
		p.checkDomainHTTPS(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Platform) recheckDomains(ctx context.Context) {
	domains, err := p.app.FindAllRecords("domains")
	if err != nil {
		return
	}
	lookup := newDomainLookup(p.app)
	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		if !d.GetDateTime("expires_at").IsZero() && d.GetDateTime("expires_at").Time().Before(time.Now()) {
			_ = p.app.Delete(d)
			continue
		}
		interval := 5 * time.Minute
		if lookup.active(d) {
			interval = time.Hour
		}
		if time.Since(d.GetDateTime("last_checked_at").Time()) >= interval {
			if err := verifyDomain(ctx, p.app, d.Id); err != nil && ctx.Err() == nil {
				p.app.Logger().Warn("checking custom domain DNS", "domain", d.Id, "error", err)
			}
		}
	}
}

// Probe the service's region edge at edge (host:port), not arbitrary DNS destinations. A valid
// certificate and our domain-specific marker prove both HTTPS and the applied route. No redirects.
func probeDomainHTTPS(ctx context.Context, host, id, edge string) error {
	transport := &http.Transport{TLSClientConfig: &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", edge)
	}}
	return probeDomainHTTPSWithTransport(ctx, host, id, transport)
}

func probeDomainHTTPSWithTransport(ctx context.Context, host, id string, transport *http.Transport) error {
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+host+domainProbePath, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, 256))
	if err != nil {
		return err
	}
	if res.StatusCode != 200 || string(body) != id {
		return fmt.Errorf("edge has not applied the domain route")
	}
	return nil
}

func (p *Platform) checkDomainHTTPS(ctx context.Context) {
	domains, err := p.app.FindAllRecords("domains")
	if err != nil {
		return
	}
	lookup := newDomainLookup(p.app)
	for _, d := range domains {
		if ctx.Err() != nil {
			return
		}
		if !lookup.active(d) || !d.GetDateTime("dns_failed_since").IsZero() {
			continue
		}
		interval := time.Minute
		if d.GetString("status") == "ready" {
			interval = 5 * time.Minute
		}
		if time.Since(d.GetDateTime("https_checked_at").Time()) < interval {
			continue
		}
		// The edge skips an uploaded certificate that overlaps other hostnames, so say why.
		var conflict string
		var probeErr error
		edge := "127.0.0.1:443"
		if svc := lookup.service(d.GetString("service")); svc != nil {
			edge = edgeDialAddress(p.app, serviceRegionID(p.app, svc))
		}
		if d.GetString("certificate_mode") == "uploaded" {
			if conflict = uploadedCertificateConflict(p.app, d); conflict != "" {
				probeErr = errors.New(conflict)
			} else {
				probeErr = probeUploadedDomainHTTPS(ctx, d, edge)
			}
		} else {
			probeErr = probeDomainHTTPS(ctx, d.GetString("hostname"), d.Id, edge)
		}
		_ = p.app.RunInTransaction(func(tx core.App) error {
			fresh, err := tx.FindRecordById("domains", d.Id)
			if err != nil {
				return nil
			}
			for _, field := range []string{"verified_target", "verification_method", "certificate_mode", "certificate_fingerprint"} {
				if fresh.GetString(field) != d.GetString(field) {
					return nil
				}
			}
			if !domainActive(tx, fresh) || !fresh.GetDateTime("dns_failed_since").IsZero() {
				return nil
			}
			uploaded := fresh.GetString("certificate_mode") == "uploaded"
			expires := fresh.GetDateTime("certificate_expires_at").Time()
			fresh.Set("https_checked_at", types.NowDateTime())
			switch {
			case probeErr == nil:
				fresh.Set("status", "ready")
				fresh.Set("last_error", "")
				if uploaded && time.Until(expires) < certificateRenewAhead {
					fresh.Set("last_error", "This uploaded certificate expires soon or has expired. Upload a replacement: uploaded certificates are not renewed automatically.")
				}
			case conflict != "":
				fresh.Set("status", "attention")
				fresh.Set("last_error", conflict)
			case uploaded:
				fresh.Set("status", "configuring")
				fresh.Set("last_error", "Waiting for the edge to serve the uploaded certificate and domain route.")
			default:
				fresh.Set("status", "configuring")
				fresh.Set("last_error", "Waiting for the edge route and a trusted HTTPS certificate. Check that DNS points to the service hostname and ports 80 and 443 are reachable.")
			}
			return tx.Save(fresh)
		})
	}
}

// The edge redirects only while the domain stays verified; enabling needs it verified now.
func (p *Platform) setDomainRedirect(e *core.RequestEvent) error {
	d, err := domainForAdmin(e)
	if err != nil {
		return err
	}
	var body struct {
		Enabled bool `json:"enabled"`
	}
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Send enabled true or false.", nil)
	}
	if body.Enabled && !domainActive(e.App, d) {
		return e.BadRequestError("Verify this domain before redirecting the service hostname to it.", nil)
	}
	var saved *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		domains, err := tx.FindAllRecords("domains", dbx.HashExp{"service": d.GetString("service")})
		if err != nil {
			return err
		}
		for _, other := range domains {
			want := body.Enabled && other.Id == d.Id
			if other.Id == d.Id {
				saved = other
			}
			if other.GetBool("redirect_default") == want {
				continue
			}
			other.Set("redirect_default", want)
			if err := tx.Save(other); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	return e.JSON(http.StatusOK, saved)
}
