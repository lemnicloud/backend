package platform

import (
	"angelcloud/backend/s3auth"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	storagev1 "angelcloud/backend/api/storage/v1"
	"angelcloud/backend/internal/platformkey"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func onlyPresignQuery(values url.Values) bool {
	for key := range values {
		if !strings.HasPrefix(key, "X-Amz-") {
			return false
		}
	}
	return true
}

type storageControl struct {
	storagev1.UnimplementedStorageControlServer
	p *Platform
}

func directS3Enabled(app core.App, ns string) bool {
	return directS3Namespaces(app)[ns]
}
func storageToken(app core.App, runner, instance string, edge *core.Record) (string, error) {
	key, err := platformkey.StorageSessionKey(app.DataDir())
	if err != nil {
		return "", err
	}
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s", runner, instance, edge.Id, edge.GetString("token_hash"))
	return hex.EncodeToString(h.Sum(nil)), nil
}
func storageEndpoint(endpoint, private string) error {
	address := endpoint
	if strings.Contains(address, "://") {
		u, err := url.Parse(address)
		if err != nil || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
			return fmt.Errorf("invalid storage endpoint")
		}
		address = u.Host
	}
	host, port, err := net.SplitHostPort(address)
	if err != nil || port == "" {
		return fmt.Errorf("storage endpoint must be host:port")
	}
	numericPort, portErr := strconv.Atoi(port)
	if portErr != nil || numericPort < 1 || numericPort > 65535 {
		return fmt.Errorf("invalid storage port")
	}
	ip := net.ParseIP(host)
	registered := net.ParseIP(private)
	if ip == nil || registered == nil || !ip.Equal(registered) || ip.IsUnspecified() || (!ip.IsPrivate() && !ip.IsLoopback()) {
		return fmt.Errorf("storage endpoint must use the registered private address")
	}
	return nil
}

// renderStoragePolicy builds one runner's S3 policy: the buckets, keys and edges of the
// namespaces with a bucket on that runner, within the runner's region, on that region's S3
// domain. It reads outside any transaction, so a large platform doesn't hold the write lock;
// the result is hashed, and a change sends it again.
func renderStoragePolicy(app core.App, runner, instance, session string) (*storagev1.PolicyState, error) {
	region := ""
	if r, err := app.FindRecordById("runners", runner); err == nil {
		region = runnerRegionID(app, r)
	}
	p := &storagev1.PolicyState{RunnerId: runner, InstanceId: instance, SessionId: session, StorageDomain: storageDomain(app, region), ProtocolVersion: 1}
	regions, err := loadRegionIndex(app)
	if err != nil {
		return nil, err
	}
	direct := directS3Namespaces(app)
	local, err := app.FindRecordsByFilter("volumes", "s3=true && status='ready' && desired_state!='deleted' && runner={:runner}", "", 0, 0, dbx.Params{"runner": runner})
	if err != nil {
		return nil, err
	}
	var nsIDs []any
	seen := map[string]bool{}
	for _, v := range local {
		id := v.GetString("namespace")
		if direct[id] && !seen[id] {
			seen[id] = true
			nsIDs = append(nsIDs, id)
		}
	}
	if len(nsIDs) > 0 {
		var volumes []*core.Record
		if err := app.RecordQuery("volumes").AndWhere(dbx.In("namespace", nsIDs...)).AndWhere(dbx.NewExp("s3=true AND status='ready' AND desired_state!='deleted'")).OrderBy("id").All(&volumes); err != nil {
			return nil, err
		}
		namespaces := map[string]*core.Record{}
		runners := map[string]*core.Record{}
		for _, v := range volumes {
			if regions.pool[v.GetString("pool")] != region {
				continue
			}
			ns := namespaces[v.GetString("namespace")]
			if ns == nil {
				if ns, err = app.FindRecordById("namespaces", v.GetString("namespace")); err != nil {
					return nil, err
				}
				namespaces[ns.Id] = ns
			}
			r := runners[v.GetString("runner")]
			if r == nil {
				if r, err = app.FindRecordById("runners", v.GetString("runner")); err != nil {
					return nil, err
				}
				runners[r.Id] = r
			}
			writable := allowedWhileOverdrawn("upload") || !namespaceOverdrawn(ns)
			p.Buckets = append(p.Buckets, &storagev1.Bucket{Id: v.Id, NamespaceId: ns.Id, NamespaceSlug: ns.GetString("slug"), Name: v.GetString("name"), RunnerId: r.Id, Endpoint: r.GetString("grpc_endpoint"), InstanceId: r.GetString("storage_instance"), Public: v.GetBool("public"), Writable: writable, LogsAccountId: fmt.Sprint(ns.GetInt("logs_account_id")), CreatedUnixMs: v.GetDateTime("created").Time().UnixMilli()})
		}
		var secrets []*core.Record
		if err := app.RecordQuery("secrets").AndWhere(dbx.In("namespace", nsIDs...)).AndWhere(dbx.HashExp{"kind": secretS3}).OrderBy("id").All(&secrets); err != nil {
			return nil, err
		}
		for _, secret := range secrets {
			value, err := sealedValue(app, secret, "secret")
			if err != nil {
				return nil, err
			}
			p.Credentials = append(p.Credentials, &storagev1.Credential{AccessKeyId: secret.GetString("access_key_id"), NamespaceId: secret.GetString("namespace"), Secret: value})
		}
	}
	// Only the region's edges may reach this runner's buckets.
	edges, err := app.FindRecordsByFilter("edges", "region = {:region}", "id", 0, 0, dbx.Params{"region": region})
	if err != nil {
		return nil, err
	}
	for _, edge := range edges {
		if region == "" || len(edge.GetString("token_hash")) != 64 {
			continue
		}
		token, err := storageToken(app, runner, instance, edge)
		if err != nil {
			return nil, err
		}
		p.Edges = append(p.Edges, &storagev1.EdgeTrust{EdgeId: edge.Id, Token: token})
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	p.Revision = hex.EncodeToString(sum[:])
	return p, nil
}

// directS3Namespaces is the set of namespaces with direct S3 enabled.
func directS3Namespaces(app core.App) map[string]bool {
	var enabled []string
	rows, err := app.FindRecordsByFilter("platform_config", "key='storage.direct_namespaces' && scope='global'", "", 1, 0)
	if err != nil || len(rows) == 0 {
		return nil
	}
	_ = rows[0].UnmarshalJSONField("value", &enabled)
	out := make(map[string]bool, len(enabled))
	for _, id := range enabled {
		out[id] = true
	}
	return out
}

// Fields whose change can alter a storage policy, per collection. Any create or delete in
// these collections counts too.
var storagePolicyFields = map[string][]string{
	"volumes":      {"namespace", "runner", "name", "public", "s3", "status", "desired_state"},
	"secrets":      {"namespace", "kind", "access_key_id", "secret_sealed"},
	"runners":      {"grpc_endpoint", "storage_instance", "pool"},
	"edges":        {"token_hash", "region"},
	"regions":      {"s3_domain"},
	"runner_pools": {"region"},
	"namespaces":   {"slug", "logs_account_id", "kind"},
}

// storagePolicyChanged reports whether a record change can alter a storage policy.
func storagePolicyChanged(r *core.Record) bool {
	name := r.Collection().Name
	if name == "platform_config" {
		key := func(k string) bool { return k == "storage.direct_namespaces" }
		return key(r.GetString("key")) || (!r.IsNew() && key(r.Original().GetString("key")))
	}
	if r.IsNew() {
		return true
	}
	orig := r.Original()
	if name == "namespaces" && namespaceOverdrawn(orig) != namespaceOverdrawn(r) {
		return true
	}
	for _, f := range storagePolicyFields[name] {
		if fmt.Sprint(orig.Get(f)) != fmt.Sprint(r.Get(f)) {
			return true
		}
	}
	return false
}

func (p *Platform) bindStorageRevision() {
	collections := []string{"volumes", "secrets", "runners", "edges", "namespaces", "platform_config", "regions", "runner_pools"}
	bump := func(always bool) func(e *core.RecordEvent) error {
		return func(e *core.RecordEvent) error {
			changed := always || storagePolicyChanged(e.Record)
			if err := e.Next(); err != nil {
				return err
			}
			if changed {
				p.storageRev.Add(1)
			}
			return nil
		}
	}
	p.app.OnRecordCreateExecute(collections...).BindFunc(bump(false))
	p.app.OnRecordUpdateExecute(collections...).BindFunc(bump(false))
	p.app.OnRecordDeleteExecute(collections...).BindFunc(bump(true))
	// Namespace changes don't wake the global notifier; storage watchers need one.
	p.app.OnRecordAfterUpdateSuccess("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if storagePolicyChanged(e.Record) {
			p.notifier.notify()
		}
		return e.Next()
	})
}

func (s *storageControl) Watch(stream grpc.BidiStreamingServer[storagev1.PolicyAck, storagev1.PolicyState]) error {
	runner := runnerFromContext(stream.Context())
	if runner == nil {
		return status.Error(codes.Unauthenticated, "runner required")
	}
	runnerID := runner.Id
	hello, err := stream.Recv()
	if err != nil {
		return err
	}
	if hello.ProtocolVersion != 1 || len(hello.InstanceId) < 16 || len(hello.InstanceId) > 128 {
		return status.Error(codes.FailedPrecondition, "invalid storage hello")
	}
	r, err := s.p.app.FindRecordById("runners", runnerID)
	if err != nil {
		return status.Error(codes.Unauthenticated, "runner unavailable")
	}
	if err = storageEndpoint(hello.Endpoint, r.GetString("private_address")); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	session := randomHex(24)
	r.Set("grpc_endpoint", hello.Endpoint)
	r.Set("storage_instance", hello.InstanceId)
	r.Set("storage_session", session)
	r.Set("storage_revision", "")
	r.Set("storage_last_contact", "")
	if err = s.p.app.Save(r); err != nil {
		return status.Error(codes.Internal, "registering storage endpoint")
	}
	incoming := make(chan *storagev1.PolicyAck, 1)
	readErrors := make(chan error, 1)
	go func() {
		for {
			ack, e := stream.Recv()
			if e != nil {
				readErrors <- e
				return
			}
			select {
			case incoming <- ack:
			case <-stream.Context().Done():
				return
			}
		}
	}()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	ackRevision := ""
	// The last rendered policy and the storage revision it was rendered at. Wakes from the
	// global notifier (runner heartbeats among them) reuse it unless the revision moved; the
	// ticker always renders again, as a safety net for changes no hook sees.
	var cached *storagev1.PolicyState
	cachedRev := int64(-1)
	wake := "start"
	for {
		expiry, ok := expiryFromContext(stream.Context())
		if !ok || !time.Now().Before(expiry) {
			return status.Error(codes.Unauthenticated, "runner authentication expired")
		}
		authenticated, authErr := s.p.app.FindAuthRecordByToken(bearerToken(stream.Context()), core.TokenTypeAuth)
		if authErr != nil || authenticated.Id != runnerID {
			return status.Error(codes.Unauthenticated, "runner authentication revoked")
		}
		current, err := s.p.app.FindRecordById("runners", runnerID)
		if err != nil || current.GetString("storage_session") != session {
			return status.Error(codes.Aborted, "storage session superseded")
		}
		rev := s.p.storageRev.Load()
		if wake != "notify" || rev != cachedRev {
			if cached == nil || rev != cachedRev || wake == "tick" {
				cached, err = renderStoragePolicy(s.p.app, runnerID, hello.InstanceId, session)
				if err != nil {
					return status.Error(codes.Unavailable, "storage policy unavailable")
				}
				cachedRev = rev
			}
			policy := proto.Clone(cached).(*storagev1.PolicyState)
			if ackRevision == policy.Revision {
				policy.ExpiresUnixMs = min(time.Now().Add(time.Minute).UnixMilli(), expiry.UnixMilli())
				// Operational status updates do not rotate the desired-state revision.
				_, err = s.p.app.DB().NewQuery("UPDATE runners SET storage_revision={:revision},storage_last_contact={:now} WHERE id={:id} AND storage_session={:session}").Bind(dbx.Params{"revision": policy.Revision, "now": types.NowDateTime().String(), "id": runnerID, "session": session}).Execute()
				if err != nil {
					return status.Error(codes.Internal, "storage status unavailable")
				}
				if current.GetString("storage_revision") != policy.Revision && s.p.edgeNotifier != nil {
					s.p.edgeNotifier.notify()
				}
			}
			if err = stream.Send(policy); err != nil {
				return err
			}
		}
		select {
		case ack := <-incoming:
			if ack.InstanceId != hello.InstanceId || ack.Endpoint != hello.Endpoint || ack.ProtocolVersion != 1 {
				return status.Error(codes.InvalidArgument, "invalid storage ack")
			}
			ackRevision = ack.AppliedRevision
			wake = "ack"
		case err := <-readErrors:
			if err == io.EOF {
				return nil
			}
			return err
		case <-tick.C:
			wake = "tick"
		case <-s.p.notifier.wait():
			wake = "notify"
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

// appendStorageRoutes adds the S3 buckets of the edge's region, on that region's S3 domain.
func appendStorageRoutes(app core.App, edge *core.Record, snap *edgev1.Snapshot) error {
	region := edge.GetString("region")
	snap.StorageDomain = storageDomain(app, region)
	if snap.StorageDomain == "" {
		return nil
	}
	regions, err := loadRegionIndex(app)
	if err != nil {
		return err
	}
	volumes, err := app.FindRecordsByFilter("volumes", "s3=true && status='ready' && desired_state!='deleted'", "id", 0, 0)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if regions.pool[v.GetString("pool")] != region || !directS3Enabled(app, v.GetString("namespace")) {
			continue
		}
		ns, err := app.FindRecordById("namespaces", v.GetString("namespace"))
		if err != nil {
			return err
		}
		r, err := app.FindRecordById("runners", v.GetString("runner"))
		if err != nil {
			return err
		}
		if r.GetString("grpc_endpoint") == "" || r.GetString("storage_revision") == "" || time.Since(r.GetDateTime("storage_last_contact").Time()) > time.Minute {
			continue
		}
		token, err := storageToken(app, r.Id, r.GetString("storage_instance"), edge)
		if err != nil {
			return err
		}
		snap.StorageBuckets = append(snap.StorageBuckets, &edgev1.StorageBucket{NamespaceId: ns.Id, NamespaceSlug: ns.GetString("slug"), VolumeId: v.Id, Name: v.GetString("name"), RunnerId: r.Id, Endpoint: r.GetString("grpc_endpoint"), InstanceId: r.GetString("storage_instance"), EdgeToken: token, LogsAccountId: fmt.Sprint(ns.GetInt("logs_account_id")), CreatedUnixMs: v.GetDateTime("created").Time().UnixMilli()})
	}
	return nil
}

// appendPageSites adds the region's pages, available or not, so the edge answers 503 for a
// misconfigured page instead of 404. Active custom domains ride along: the edge indexes
// each hostname to the same site, answers the domain probe on it, and redirects the default
// address when redirect_host is set.
func appendPageSites(app core.App, edge *core.Record, snap *edgev1.Snapshot) error {
	region := edge.GetString("region")
	snap.PagesDomain = pagesDomain(app, region)
	if snap.PagesDomain == "" {
		return nil
	}
	pages, err := app.FindRecordsByFilter("pages", "region = {:r}", "id", 0, 0, dbx.Params{"r": region})
	if err != nil {
		return err
	}
	domains, err := app.FindRecordsByFilter("domains", "page != ''", "hostname", 0, 0)
	if err != nil {
		return err
	}
	lookup := newDomainLookup(app)
	byPage := map[string][]*core.Record{}
	for _, d := range domains {
		if lookup.active(d) {
			byPage[d.GetString("page")] = append(byPage[d.GetString("page")], d)
		}
	}
	for _, page := range pages {
		ns, err := app.FindRecordById("namespaces", page.GetString("namespace"))
		if err != nil {
			return err
		}
		_, _, available := pageStatus(app, page)
		site := &edgev1.PageSite{
			PageId:        page.Id,
			PageName:      page.GetString("name"),
			NamespaceId:   ns.Id,
			NamespaceSlug: ns.GetString("slug"),
			VolumeId:      page.GetString("volume"),
			VolumeName:    relationName(app, "volumes", page.GetString("volume")),
			Spa:           page.GetBool("spa"),
			// The edge prefixes keys with the root, so it gets the folder without slashes.
			Root:          strings.Trim(page.GetString("root"), "/"),
			Available:     available,
			LogsAccountId: fmt.Sprint(ns.GetInt("logs_account_id")),
		}
		// Domains were read sorted by hostname, so each page's list and any redirect target
		// are deterministic.
		for _, d := range byPage[page.Id] {
			site.Domains = append(site.Domains, &edgev1.PageDomain{Hostname: d.GetString("hostname"), DomainId: d.Id})
			if d.GetBool("redirect_default") && site.RedirectHost == "" {
				site.RedirectHost = d.GetString("hostname")
			}
			if err := appendUploadedDomainCertificate(app, lookup, snap, d); err != nil {
				return err
			}
		}
		snap.PageSites = append(snap.PageSites, site)
	}
	sort.Slice(snap.PageSites, func(i, j int) bool { return snap.PageSites[i].PageId < snap.PageSites[j].PageId })
	return nil
}

func (s *edgeServer) ListStorageBuckets(ctx context.Context, req *edgev1.StorageListRequest) (*edgev1.StorageListResponse, error) {
	edge, err := s.authenticate(ctx, req.EdgeId)
	if err != nil {
		return nil, err
	}
	region := edge.GetString("region")
	fail := func(status int, code string) (*edgev1.StorageListResponse, error) {
		return &edgev1.StorageListResponse{Status: int32(status), Code: code}, nil
	}
	meta := &storagev1.SignedRequest{Method: req.Method, Authority: req.Authority, EscapedPath: req.EscapedPath, RawQuery: req.RawQuery}
	for _, h := range req.Headers {
		meta.Headers = append(meta.Headers, &storagev1.Header{Name: h.Name, Values: h.Values})
	}
	r, err := s3auth.Request(meta)
	if err != nil {
		return fail(400, "InvalidRequest")
	}
	slug, bucket, virtual, ok := s3auth.Host(r.Host, storageDomain(s.p.app, region))
	if !ok || virtual || bucket != "" || r.URL.Path != "/" || r.Method != "GET" || !onlyPresignQuery(r.URL.Query()) {
		return fail(400, "InvalidRequest")
	}
	ns, err := s.p.app.FindFirstRecordByData("namespaces", "slug", slug)
	if err != nil || !directS3Enabled(s.p.app, ns.Id) {
		return fail(404, "NoSuchBucket")
	}
	id, supplied, parsed := s3auth.AccessKey(r)
	if !supplied || !parsed {
		return fail(403, "AccessDenied")
	}
	secret, err := s.p.app.FindFirstRecordByFilter("secrets", "kind='s3' && namespace={:ns} && access_key_id={:key}", dbx.Params{"ns": ns.Id, "key": id})
	if err != nil {
		return fail(403, "SignatureDoesNotMatch")
	}
	value, err := sealedValue(s.p.app, secret, "secret")
	if err != nil || !s3auth.Verify(r, value, time.Now().UTC()) {
		return fail(403, "SignatureDoesNotMatch")
	}
	rows, err := s.p.app.FindRecordsByFilter("volumes", "namespace={:ns} && s3=true && status='ready' && desired_state!='deleted'", "name", 0, 0, dbx.Params{"ns": ns.Id})
	if err != nil {
		return nil, status.Error(codes.Unavailable, "bucket metadata unavailable")
	}
	out := &edgev1.StorageListResponse{Status: 200, NamespaceId: ns.Id, LogsAccountId: fmt.Sprint(ns.GetInt("logs_account_id"))}
	for _, v := range rows {
		if volumeRegionID(s.p.app, v) != region {
			continue
		}
		out.Buckets = append(out.Buckets, &edgev1.StorageBucket{Name: v.GetString("name"), CreatedUnixMs: v.GetDateTime("created").Time().UnixMilli()})
	}
	return out, nil
}
