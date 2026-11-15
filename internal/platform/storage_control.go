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

const storageDomainKey = "storage.domain"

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
	var enabled []string
	rows, err := app.FindRecordsByFilter("platform_config", "key='storage.direct_namespaces' && scope='global'", "", 1, 0)
	if err != nil || len(rows) == 0 {
		return false
	}
	_ = rows[0].UnmarshalJSONField("value", &enabled)
	for _, id := range enabled {
		if id == ns {
			return true
		}
	}
	return false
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
func renderStoragePolicy(app core.App, runner, instance, session string) (*storagev1.PolicyState, error) {
	p := &storagev1.PolicyState{RunnerId: runner, InstanceId: instance, SessionId: session, StorageDomain: configString(app, "storage.domain"), ProtocolVersion: 1}
	err := app.RunInTransaction(func(tx core.App) error {
		volumes, err := tx.FindRecordsByFilter("volumes", "s3=true && status='ready' && desired_state!='deleted'", "id", 0, 0)
		if err != nil {
			return err
		}
		localNS := map[string]bool{}
		for _, v := range volumes {
			if v.GetString("runner") == runner && directS3Enabled(tx, v.GetString("namespace")) {
				localNS[v.GetString("namespace")] = true
			}
		}
		for _, v := range volumes {
			nsID := v.GetString("namespace")
			if !localNS[nsID] {
				continue
			}
			ns, err := tx.FindRecordById("namespaces", nsID)
			if err != nil {
				return err
			}
			r, err := tx.FindRecordById("runners", v.GetString("runner"))
			if err != nil {
				return err
			}
			p.Buckets = append(p.Buckets, &storagev1.Bucket{Id: v.Id, NamespaceId: ns.Id, NamespaceSlug: ns.GetString("slug"), Name: v.GetString("name"), RunnerId: r.Id, Endpoint: r.GetString("grpc_endpoint"), InstanceId: r.GetString("storage_instance"), Public: v.GetBool("public"), Writable: checkVolumeOverdrawn(tx, v, "upload") == nil, LogsAccountId: fmt.Sprint(ns.GetInt("logs_account_id")), CreatedUnixMs: v.GetDateTime("created").Time().UnixMilli()})
		}
		secrets, err := tx.FindRecordsByFilter("secrets", "kind='s3'", "id", 0, 0)
		if err != nil {
			return err
		}
		for _, secret := range secrets {
			if !localNS[secret.GetString("namespace")] {
				continue
			}
			value, err := sealedValue(tx, secret, "secret")
			if err != nil {
				return err
			}
			p.Credentials = append(p.Credentials, &storagev1.Credential{AccessKeyId: secret.GetString("access_key_id"), NamespaceId: secret.GetString("namespace"), Secret: value})
		}
		edges, err := tx.FindRecordsByFilter("edges", "driver='kproxy'", "id", 0, 0)
		if err != nil {
			return err
		}
		for _, edge := range edges {
			if len(edge.GetString("token_hash")) != 64 {
				continue
			}
			token, err := storageToken(tx, runner, instance, edge)
			if err != nil {
				return err
			}
			p.Edges = append(p.Edges, &storagev1.EdgeTrust{EdgeId: edge.Id, Token: token})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	raw, err := proto.MarshalOptions{Deterministic: true}.Marshal(p)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(raw)
	p.Revision = hex.EncodeToString(sum[:])
	return p, nil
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
		policy, err := renderStoragePolicy(s.p.app, runnerID, hello.InstanceId, session)
		if err != nil {
			return status.Error(codes.Unavailable, "storage policy unavailable")
		}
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
		select {
		case ack := <-incoming:
			if ack.InstanceId != hello.InstanceId || ack.Endpoint != hello.Endpoint || ack.ProtocolVersion != 1 {
				return status.Error(codes.InvalidArgument, "invalid storage ack")
			}
			ackRevision = ack.AppliedRevision
		case err := <-readErrors:
			if err == io.EOF {
				return nil
			}
			return err
		case <-tick.C:
		case <-s.p.notifier.wait():
		case <-stream.Context().Done():
			return stream.Context().Err()
		}
	}
}

func appendStorageRoutes(app core.App, edge *core.Record, snap *edgev1.Snapshot) error {
	snap.StorageDomain = configString(app, "storage.domain")
	if snap.StorageDomain == "" {
		return nil
	}
	volumes, err := app.FindRecordsByFilter("volumes", "s3=true && status='ready' && desired_state!='deleted'", "id", 0, 0)
	if err != nil {
		return err
	}
	for _, v := range volumes {
		if !directS3Enabled(app, v.GetString("namespace")) {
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

func (s *edgeServer) ListStorageBuckets(ctx context.Context, req *edgev1.StorageListRequest) (*edgev1.StorageListResponse, error) {
	if _, err := s.authenticate(ctx, req.EdgeId); err != nil {
		return nil, err
	}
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
	slug, bucket, virtual, ok := s3auth.Host(r.Host, configString(s.p.app, "storage.domain"))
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
		out.Buckets = append(out.Buckets, &edgev1.StorageBucket{Name: v.GetString("name"), CreatedUnixMs: v.GetDateTime("created").Time().UnixMilli()})
	}
	return out, nil
}
