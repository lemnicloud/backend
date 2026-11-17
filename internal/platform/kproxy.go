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
	if req.ProtocolVersion != 1 {
		return status.Error(codes.FailedPrecondition, "unsupported edge protocol")
	}
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	edge, err := s.authenticate(stream.Context(), req.EdgeId)
	if err != nil {
		return err
	}
	caps := []string{}
	for _, kind := range []string{"crowdsec_ip", "appsec", "anubis"} {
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
				if err = stream.Send(snap); err != nil {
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
		snap, err := renderKproxySnapshot(s.p.app, edge)
		if err != nil {
			return nil, status.Error(codes.Unavailable, "edge configuration unavailable")
		}
		if snap.Revision != req.Revision {
			return nil, status.Error(codes.FailedPrecondition, "configuration has changed")
		}
		cols["applied_config"] = req.Revision
	}
	if _, err = s.p.app.DB().Update("edges", cols, dbx.HashExp{"id": edge.Id}).Execute(); err != nil {
		return nil, status.Error(codes.Internal, "could not record edge status")
	}
	return &edgev1.ReportResponse{}, nil
}

var acmeTokenPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

func (s *edgeServer) GetACMEChallenge(ctx context.Context, req *edgev1.ACMEChallengeRequest) (*edgev1.ACMEChallengeResponse, error) {
	if _, err := s.authenticate(ctx, req.EdgeId); err != nil {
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
	svc, err := webServiceByHost(s.p.app, host, configString(s.p.app, "services.domain"))
	if err != nil {
		return nil, status.Error(codes.Unavailable, "hostname lookup unavailable")
	}
	allowed := svc != nil
	if !allowed {
		if domain, err := s.p.app.FindFirstRecordByData("domains", "hostname", host); err == nil {
			allowed = domainActive(s.p.app, domain)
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

func renderKproxySnapshot(app core.App, edge *core.Record) (*edgev1.Snapshot, error) {
	domain := configString(app, "services.domain")
	if domain == "" {
		return nil, fmt.Errorf("services.domain is not configured")
	}
	snap := &edgev1.Snapshot{ProtocolVersion: 1}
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
	services, err := app.FindAllRecords("services", dbx.HashExp{"type": "web"})
	if err != nil {
		return nil, err
	}
	byID := map[string]*core.Record{}
	for _, svc := range services {
		byID[svc.Id] = svc
	}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"desired_state": "running", "actual_state": "running"})
	if err != nil {
		return nil, err
	}
	upstreams := func(svc *core.Record, slot int) []string {
		var out []string
		for _, c := range cells {
			if c.GetString("service") != svc.Id || c.GetDateTime("ready_at").IsZero() || net.ParseIP(c.GetString("ip")) == nil {
				continue
			}
			release, err := app.FindRecordById("releases", c.GetString("release"))
			if err != nil {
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
					route.Traffic = traffic
					route.AnubisEnabled = svc.GetBool("anubis_enabled")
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
			if d.GetString("certificate_mode") == "uploaded" && lookup.uploadedConflict(d) == "" {
				chain, err := decryptDomainMaterial(app, d.Id, "certificate_pem", d.GetString("certificate_pem"))
				if err != nil {
					return nil, err
				}
				key, err := decryptDomainKey(app, d.Id, d.GetString("certificate_key_encrypted"))
				if err != nil {
					return nil, err
				}
				// Restrict selection to this domain even when the supplied certificate covers others.
				snap.Certificates = append(snap.Certificates, &edgev1.Certificate{Names: []string{d.GetString("hostname")}, CertificatePem: chain, PrivateKeyPem: key})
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
			snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: hosts, Path: r.GetString("path"), Exact: r.GetBool("exact"), StripPath: r.GetBool("strip_path"), Upstreams: upstreams(target, slot), Identity: identity(target)})
		}
		snap.Routes = append(snap.Routes, &edgev1.Route{Hosts: hosts, Identity: identity(svc), Upstreams: upstreams(svc, 0)})
		deferPolicy()
	}
	if err = appendStorageRoutes(app, edge, snap); err != nil {
		return nil, err
	}
	if err = appendKproxyCertificates(app, edge, snap); err != nil {
		return nil, err
	}
	sort.SliceStable(snap.Certificates, func(i, j int) bool {
		return strings.Join(snap.Certificates[i].Names, ",") < strings.Join(snap.Certificates[j].Names, ",")
	})
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(snap)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	snap.Revision = hex.EncodeToString(sum[:])
	snap.StorageExpiresUnixMs = time.Now().Add(time.Minute).UnixMilli()
	return snap, nil
}
