package platform

import (
	"angelcloud/backend/internal/migrations"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/caddyserver/certmagic"
	"net"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type edgeServer struct {
	edgev1.UnimplementedEdgeServer
	p               *Platform
	challengeLookup func(string) (certmagic.Challenge, bool)
}

// Edge credentials are separate from runner identities. Revocation is checked
// throughout a watch, so an established stream cannot retain revoked access.
func (s *edgeServer) authenticate(ctx context.Context, id string) (*core.Record, error) {
	edge, err := s.p.app.FindRecordById("edges", id)
	token := bearerToken(ctx)
	digest := sha256.Sum256([]byte(token))
	if err != nil || len(token) < 32 || subtle.ConstantTimeCompare([]byte(edge.GetString("token_hash")), []byte(hex.EncodeToString(digest[:]))) != 1 {
		return nil, status.Error(codes.Unauthenticated, "edge authentication required")
	}
	return edge, nil
}
func (s *edgeServer) Watch(req *edgev1.WatchRequest, stream grpc.ServerStreamingServer[edgev1.Snapshot]) error {
	// Protocol 1 carries certificate PEMs in every snapshot. Protocol 2 carries their
	// hashes, and the edge fetches what it lacks with GetCertificates.
	if req.ProtocolVersion != 1 && req.ProtocolVersion != 2 {
		return status.Error(codes.FailedPrecondition, "unsupported edge protocol")
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	edge, err := s.authenticate(stream.Context(), req.EdgeId)
	if err != nil {
		return err
	}
	caps := []string{}
	for _, kind := range []string{"crowdsec_ip", "appsec", "anubis", "ondemand_wake"} {
		if slices.Contains(req.TrafficCapabilities, kind) {
			caps = append(caps, kind)
		}
	}
	raw, _ := json.Marshal(caps)
	if _, err = s.p.app.DB().Update("edges", dbx.Params{"traffic_capabilities": string(raw)}, dbx.HashExp{"id": edge.Id}).Execute(); err != nil {
		return status.Error(codes.Internal, "could not record edge capabilities")
	}
	last := ""
	lastSent := time.Time{}
	dirty := true
	for {
		var changed <-chan struct{}
		if s.p.edgeNotifier != nil {
			changed = s.p.edgeNotifier.wait()
		}
		edge, err := s.authenticate(stream.Context(), req.EdgeId)
		if err != nil {
			return err
		}
		if dirty || time.Since(lastSent) > 30*time.Second {
			snap, err := renderKproxySnapshot(s.p.app, edge)
			if err != nil {
				s.p.app.Logger().Error("rendering kproxy snapshot", "edge", edge.Id, "error", err)
				return status.Error(codes.Unavailable, "edge configuration unavailable")
			}
			if err := checkTrafficCapabilities(snap, caps); err != nil {
				return status.Error(codes.FailedPrecondition, err.Error())
			}
			if snap.Revision != last || time.Since(lastSent) > 30*time.Second {
				s.p.rememberSent(edge.Id, snap)
				out := snap
				if req.ProtocolVersion == 2 {
					out = withoutCertificatePEM(snap)
				}
				if err = stream.Send(out); err != nil {
					return err
				}
				last = snap.Revision
				lastSent = time.Now()
			}
			dirty = false
		}
		select {
		case <-stream.Context().Done():
			return stream.Context().Err()
		case <-changed:
			dirty = true
		case <-ticker.C:
			dirty = s.p.edgeNotifier == nil
		}
	}
}
func (s *edgeServer) Report(ctx context.Context, req *edgev1.ReportRequest) (*edgev1.ReportResponse, error) {
	edge, err := s.authenticate(ctx, req.EdgeId)
	if err != nil {
		return nil, err
	}
	if len(req.Revision) != 64 {
		return nil, status.Error(codes.InvalidArgument, "invalid configuration revision")
	}
	cols := dbx.Params{"last_contact": types.NowDateTime().String(), "last_error": ""}
	if req.Error != "" {
		cols["last_error"] = "kproxy rejected configuration"
	} else {
		// Compare with what this edge's watch stream sent, without rendering again. After a
		// backend restart there is nothing remembered yet, so render once.
		current := ""
		if sent, ok := s.p.edgeSent.Load(edge.Id); ok {
			current = sent.(*edgeSentState).revision
		} else {
			snap, err := renderKproxySnapshot(s.p.app, edge)
			if err != nil {
				return nil, status.Error(codes.Unavailable, "edge configuration unavailable")
			}
			current = snap.Revision
		}
		if current != req.Revision {
			return nil, status.Error(codes.FailedPrecondition, "configuration has changed")
		}
		cols["applied_config"] = req.Revision
		if skipped := skippedCertificateNames(req.SkippedCertificates); skipped != "" {
			cols["last_error"] = "Certificates not loaded: " + skipped
		}
	}
	if _, err = s.p.app.DB().Update("edges", cols, dbx.HashExp{"id": edge.Id}).Execute(); err != nil {
		return nil, status.Error(codes.Internal, "could not record edge status")
	}
	return &edgev1.ReportResponse{}, nil
}

var acmeTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

func (s *edgeServer) GetACMEChallenge(ctx context.Context, req *edgev1.ACMEChallengeRequest) (*edgev1.ACMEChallengeResponse, error) {
	edge, err := s.authenticate(ctx, req.EdgeId)
	if err != nil {
		return nil, err
	}
	host := strings.ToLower(strings.TrimSuffix(req.Hostname, "."))
	if len(host) == 0 || len(host) > 253 || !acmeTokenPattern.MatchString(req.Token) {
		return nil, status.Error(codes.InvalidArgument, "invalid ACME challenge")
	}
	for _, label := range strings.Split(host, ".") {
		if !migrations.DNSLabelRe.MatchString(label) {
			return nil, status.Error(codes.InvalidArgument, "invalid ACME hostname")
		}
	}
	// Only a name this edge issues with HTTP-01 has a challenge to answer.
	needs, err := certificateNeeds(s.p.app, edge)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "hostname lookup unavailable")
	}
	allowed := false
	for _, n := range needs {
		if n.subject == host && !n.dns {
			allowed = true
		}
	}
	if !allowed {
		return nil, status.Error(codes.NotFound, "ACME challenge not found")
	}
	lookup := s.challengeLookup
	if lookup == nil {
		lookup = certmagic.GetACMEChallenge
	}
	challenge, ok := lookup(host)
	if !ok || challenge.Type != "http-01" || challenge.Token != req.Token || challenge.KeyAuthorization == "" {
		return nil, status.Error(codes.NotFound, "ACME challenge not found")
	}
	return &edgev1.ACMEChallengeResponse{KeyAuthorization: challenge.KeyAuthorization}, nil
}

// appendUploadedDomainCertificate adds a domain's uploaded pair to the snapshot, restricted
// to its hostname, unless another active owner conflicts with its names.
func appendUploadedDomainCertificate(app core.App, lookup *domainLookup, snap *edgev1.Snapshot, d *core.Record) error {
	if d.GetString("certificate_mode") != "uploaded" || lookup.uploadedConflict(d) != "" {
		return nil
	}
	m, err := domainUploadedMaterial(app, d)
	if err != nil {
		return err
	}
	// Restrict selection to this domain even when the supplied certificate covers others.
	snap.Certificates = append(snap.Certificates, &edgev1.Certificate{Names: []string{d.GetString("hostname")}, CertificatePem: m.chain, PrivateKeyPem: m.key})
	return nil
}

// renderKproxySnapshot is what an edge serves: its region's web services, custom domains,
// routes and S3 buckets, on that region's domains.
func renderKproxySnapshot(app core.App, edge *core.Record) (*edgev1.Snapshot, error) {
	region := findRegion(app, edge.GetString("region"))
	if region == nil {
		return nil, fmt.Errorf("the edge has no region")
	}
	domain := region.GetString("services_domain")
	regions, err := loadRegionIndex(app)
	if err != nil {
		return nil, err
	}
	snap := &edgev1.Snapshot{ProtocolVersion: 1, OndemandIdleTimeoutSec: onDemandSeconds(app, onDemandIdleTimeoutKey, 300), OndemandWakeTimeoutSec: onDemandSeconds(app, onDemandWakeTimeoutKey, 60)}
	var capabilities []string
	_ = edge.UnmarshalJSONField("traffic_capabilities", &capabilities)
	supportsWake := slices.Contains(capabilities, "ondemand_wake")
	_ = edge.UnmarshalJSONField("trusted_proxy_cidrs", &snap.TrustedProxyCidrs)
	_ = edge.UnmarshalJSONField("client_ip_headers", &snap.ClientIpHeaders)
	for _, cidr := range snap.TrustedProxyCidrs {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return nil, fmt.Errorf("invalid trusted proxy CIDR")
		}
	}
	namespaces, err := app.FindAllRecords("namespaces")
	if err != nil {
		return nil, err
	}
	sort.Slice(namespaces, func(i, j int) bool { return namespaces[i].Id < namespaces[j].Id })
	nsByID := map[string]*core.Record{}
	for _, ns := range namespaces {
		nsByID[ns.Id] = ns
	}
	allServices, err := app.FindAllRecords("services", dbx.HashExp{"type": "web"})
	if err != nil {
		return nil, err
	}
	services := allServices[:0]
	for _, svc := range allServices {
		if regions.service(svc) == region.Id {
			services = append(services, svc)
		}
	}
	byID := map[string]*core.Record{}
	wakeable := map[string]bool{}
	for _, svc := range services {
		if supportsWake && configuredOnDemand(svc) {
			wakeable[svc.Id] = onDemandEligible(app, svc)
		}
		byID[svc.Id] = svc
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"desired_state": "running", "actual_state": "running"})
	if err != nil {
		return nil, err
	}
	// One query for the releases of every running cell, not one per cell.
	releaseIDs := make([]string, 0, len(cells))
	for _, c := range cells {
		releaseIDs = append(releaseIDs, c.GetString("release"))
	}
	releaseRecords, err := app.FindRecordsByIds("releases", releaseIDs)
	if err != nil {
		return nil, err
	}
	releases := make(map[string]*core.Record, len(releaseRecords))
	for _, r := range releaseRecords {
		releases[r.Id] = r
	}
	allocations := map[string][]string{}
	for _, c := range cells {
		if wakeable[c.GetString("service")] && !c.GetDateTime("ready_at").IsZero() {
			id := c.GetString("service")
			allocations[id] = append(allocations[id], c.Id)
		}
	}
	for _, ids := range allocations {
		sort.Strings(ids)
	}
	upstreams := func(svc *core.Record, slot int) []string {
		var out []string
		for _, c := range cells {
			if c.GetString("service") != svc.Id || c.GetDateTime("ready_at").IsZero() || net.ParseIP(c.GetString("ip")) == nil {
				continue
			}
			release := releases[c.GetString("release")]
			if release == nil {
				continue
			}
			if port := configuredPort(release, slot); port != 0 {
				out = append(out, net.JoinHostPort(c.GetString("ip"), fmt.Sprint(port)))
			}
		}
		sort.Strings(out)
		return out
	}
	identity := func(svc *core.Record) *edgev1.Identity {
		ns := nsByID[svc.GetString("namespace")]
		account := "0"
		if ns != nil {
			account = fmt.Sprint(ns.GetInt("logs_account_id"))
		}
		return &edgev1.Identity{NamespaceId: svc.GetString("namespace"), ServiceId: svc.Id, ServiceName: svc.GetString("name"), LogsAccountId: account}
	}
	// The header each runtime's services get the client address in, besides X-Real-IP and
	// X-Forwarded-For (runtimes.client_ip_header).
	clientIPHeaders := map[string]string{}
	headerRuntimes, err := app.FindAllRecords("runtimes", dbx.Not(dbx.HashExp{"client_ip_header": ""}))
	if err != nil {
		return nil, err
	}
	for _, r := range headerRuntimes {
		clientIPHeaders[r.Id] = r.GetString("client_ip_header")
	}
	// A saved runtime change isn't deployed yet, so the routes keep the header of the runtime
	// the cells run (releases.runtime), like Stay Current does.
	headerReleaseIDs := make([]string, 0, len(allServices))
	for _, svc := range allServices {
		if id := svc.GetString("release"); id != "" {
			headerReleaseIDs = append(headerReleaseIDs, id)
		}
	}
	headerReleaseRuntime := map[string]string{}
	if len(headerReleaseIDs) > 0 {
		releases, err := app.FindRecordsByIds("releases", headerReleaseIDs)
		if err != nil {
			return nil, err
		}
		for _, rel := range releases {
			headerReleaseRuntime[rel.Id] = rel.GetString("runtime")
		}
	}
	clientIPHeader := func(svc *core.Record) string {
		runtimeID := svc.GetString("runtime")
		if id := headerReleaseRuntime[svc.GetString("release")]; id != "" {
			runtimeID = id
		}
		return clientIPHeaders[runtimeID]
	}
	domains, err := app.FindAllRecords("domains")
	if err != nil {
		return nil, err
	}
	sort.Slice(domains, func(i, j int) bool { return domains[i].GetString("hostname") < domains[j].GetString("hostname") })
	lookup := newDomainLookup(app)
	lookup.domains = domains
	paths, err := app.FindAllRecords("service_routes")
	if err != nil {
		return nil, err
	}
	sort.Slice(services, func(i, j int) bool { return services[i].Id < services[j].Id })
	sort.Slice(paths, func(i, j int) bool {
		a, b := paths[i], paths[j]
		if len(a.GetString("path")) != len(b.GetString("path")) {
			return len(a.GetString("path")) > len(b.GetString("path"))
		}
		if a.GetBool("exact") != b.GetBool("exact") {
			return a.GetBool("exact")
		}
		return a.Id < b.Id
	})
	for _, svc := range services {
		ns := nsByID[svc.GetString("namespace")]
		if ns == nil {
			return nil, fmt.Errorf("service namespace missing")
		}
		traffic, err := serviceTrafficPolicy(app, svc, false)
		if err != nil {
			return nil, err
		}
		routeStart := len(snap.Routes)
		deferPolicy := func() {
			for _, route := range snap.Routes[routeStart:] {
				if route.ResponseStatus == 0 {
					route.Traffic = traffic.CrowdSec
					route.AnubisEnabled = traffic.Anubis
				}
			}
		}
		host := serviceHost(svc.GetString("name"), ns.GetString("slug"), domain)
		hosts := []string{host}
		redirect := ""
		for _, d := range domains {
			if d.GetString("service") != svc.Id || !lookup.active(d) {
				continue
			}
			hosts = append(hosts, d.GetString("hostname"))
			if d.GetBool("redirect_default") {
				redirect = d.GetString("hostname")
			}
			if err := appendUploadedDomainCertificate(app, lookup, snap, d); err != nil {
				return nil, err
			}
		}
		if redirect != "" {
			snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: []string{host}, Identity: identity(svc), RedirectHost: redirect})
			hosts = hosts[1:]
		}
		sort.Strings(hosts)
		// Domain probes are answered before application routes, including / routes.
		for _, d := range domains {
			if d.GetString("service") == svc.Id && lookup.active(d) {
				snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: []string{d.GetString("hostname")}, Path: domainProbePath, Exact: true, ResponseBody: d.Id, ResponseStatus: 200, Identity: identity(svc)})
			}
		}
		for _, r := range paths {
			if r.GetString("service") != svc.Id {
				continue
			}
			target := byID[r.GetString("target")]
			slot := r.GetInt("target_port")
			if target == nil || target.GetString("namespace") != ns.Id || (target.Id != svc.Id && slot != 0) || configuredPort(target, slot) == 0 {
				continue
			}
			snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: hosts, Path: r.GetString("path"), Exact: r.GetBool("exact"), StripPath: r.GetBool("strip_path"), Wakeable: wakeable[target.Id], Allocation: strings.Join(allocations[target.Id], ","), Upstreams: upstreams(target, slot), Identity: identity(target), ClientIpHeader: clientIPHeader(target)})
		}
		snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: hosts, Identity: identity(svc), Wakeable: wakeable[svc.Id], Allocation: strings.Join(allocations[svc.Id], ","), Upstreams: upstreams(svc, 0), ClientIpHeader: clientIPHeader(svc)})
		deferPolicy()
	}
	if err = appendStorageRoutes(app, edge, snap); err != nil {
		return nil, err
	}
	if err = appendPageSites(app, edge, snap); err != nil {
		return nil, err
	}
	if err = appendKproxyCertificates(app, edge, snap); err != nil {
		return nil, err
	}
	sort.SliceStable(snap.Certificates, func(i, j int) bool {
		return strings.Join(snap.Certificates[i].Names, ",") < strings.Join(snap.Certificates[j].Names, ",")
	})
	for _, c := range snap.Certificates {
		c.Sha256 = certificateHash(c)
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(snap)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	snap.Revision = hex.EncodeToString(sum[:])
	snap.StorageExpiresUnixMs = time.Now().Add(time.Minute).UnixMilli()
	return snap, nil
}

// certificateHash identifies a certificate and its key, so protocol 2 can send the hash
// and the edge fetch only what it doesn't hold.
func certificateHash(c *edgev1.Certificate) string {
	sum := sha256.Sum256([]byte(c.CertificatePem + "\x00" + c.PrivateKeyPem))
	return hex.EncodeToString(sum[:])
}

// edgeSentState is the last snapshot an edge's watch stream sent: its revision, and its
// certificates by hash, which GetCertificates serves.
type edgeSentState struct {
	revision     string
	certificates map[string]*edgev1.Certificate
}

func (p *Platform) rememberSent(edgeID string, snap *edgev1.Snapshot) {
	certificates := make(map[string]*edgev1.Certificate, len(snap.Certificates))
	for _, c := range snap.Certificates {
		certificates[c.Sha256] = c
	}
	p.edgeSent.Store(edgeID, &edgeSentState{revision: snap.Revision, certificates: certificates})
}

// withoutCertificatePEM is the protocol 2 form of a snapshot: certificates by name and hash.
func withoutCertificatePEM(snap *edgev1.Snapshot) *edgev1.Snapshot {
	out := proto.Clone(snap).(*edgev1.Snapshot)
	for _, c := range out.Certificates {
		c.CertificatePem = ""
		c.PrivateKeyPem = ""
	}
	return out
}

// skippedCertificateNames turns an edge's list of certificates it couldn't load into a
// short status line, keeping only names that look like hostnames.
func skippedCertificateNames(names []string) string {
	var kept []string
	for _, name := range names {
		if len(kept) == 10 {
			kept = append(kept, fmt.Sprintf("and %d more", len(names)-10))
			break
		}
		host := strings.TrimPrefix(strings.ToLower(name), "*.")
		valid := host != "" && len(host) <= 253
		for _, label := range strings.Split(host, ".") {
			valid = valid && migrations.DNSLabelRe.MatchString(label)
		}
		if valid {
			kept = append(kept, name)
		}
	}
	return strings.Join(kept, ", ")
}

const maxCertificatesPerRequest = 64

var certificateHashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

// GetCertificates returns certificates this edge's current snapshot names by hash. A hash
// the edge wasn't sent, or one that is no longer current, is left out.
func (s *edgeServer) GetCertificates(ctx context.Context, req *edgev1.CertificatesRequest) (*edgev1.CertificatesResponse, error) {
	edge, err := s.authenticate(ctx, req.EdgeId)
	if err != nil {
		return nil, err
	}
	if len(req.Sha256) == 0 || len(req.Sha256) > maxCertificatesPerRequest {
		return nil, status.Errorf(codes.InvalidArgument, "ask for 1 to %d certificates", maxCertificatesPerRequest)
	}
	for _, h := range req.Sha256 {
		if !certificateHashPattern.MatchString(h) {
			return nil, status.Error(codes.InvalidArgument, "invalid certificate hash")
		}
	}
	lookup := func() map[string]*edgev1.Certificate {
		if sent, ok := s.p.edgeSent.Load(edge.Id); ok {
			return sent.(*edgeSentState).certificates
		}
		return nil
	}
	known := lookup()
	missing := known == nil
	for _, h := range req.Sha256 {
		if known[h] == nil {
			missing = true
		}
	}
	// A certificate can change between the snapshot and this call, so look at the current one.
	if missing {
		snap, err := renderKproxySnapshot(s.p.app, edge)
		if err != nil {
			return nil, status.Error(codes.Unavailable, "edge configuration unavailable")
		}
		known = make(map[string]*edgev1.Certificate, len(snap.Certificates))
		for _, c := range snap.Certificates {
			known[c.Sha256] = c
		}
	}
	out := &edgev1.CertificatesResponse{}
	for _, h := range req.Sha256 {
		if c := known[h]; c != nil {
			out.Certificates = append(out.Certificates, c)
		}
	}
	return out, nil
}

func (s *edgeServer) Wake(ctx context.Context, r *edgev1.WakeRequest) (*edgev1.WakeResponse, error) {
	if _, err := s.authenticate(ctx, r.EdgeId); err != nil {
		return nil, err
	}
	result, err := wakeService(s.p.app, r.ServiceId)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "wake unavailable")
	}
	response := &edgev1.WakeResponse{Status: result}
	if result == "rejected" {
		response.Reason = "Service cannot wake."
		response.RetryAfterMs = 5000
	}
	return response, nil
}
func (s *edgeServer) ReportIdle(ctx context.Context, r *edgev1.IdleRequest) (*edgev1.IdleResponse, error) {
	if _, err := s.authenticate(ctx, r.EdgeId); err != nil {
		return nil, err
	}
	slept, err := s.p.sleepIdleService(r.ServiceId, r.Allocation)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "idle report unavailable")
	}
	if slept {
		return &edgev1.IdleResponse{Status: "accepted"}, nil
	}
	return &edgev1.IdleResponse{Status: "ignored"}, nil
}
