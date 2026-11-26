package platform

import (
	storagev1 "angelcloud/backend/api/storage/v1"
	"context"
	"encoding/json"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/test/bufconn"
	"net"
	"strings"
	"testing"
	"time"
)

func directStorageFixture(t *testing.T) (core.App, *core.Record, *core.Record, *core.Record, *core.Record) {
	app, svc, _ := domainFixture(t)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	available, err := app.FindRecordById("runners", firstRecordID(t, app, "runners"))
	if err != nil {
		t.Fatal(err)
	}
	available.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(available); err != nil {
		t.Fatal(err)
	}
	volume := readyVolume(t, app, ns.Id, tierPool(app, tier), "objects", true, false)
	runner, _ := app.FindRecordById("runners", volume.GetString("runner"))
	if runner == nil {
		t.Fatal("fixture runner absent")
	}
	runner.Set("grpc_endpoint", "10.67.67.1:7444")
	runner.Set("private_address", "10.67.67.1")
	runner.Set("storage_instance", strings.Repeat("i", 32))
	runner.Set("storage_revision", strings.Repeat("a", 64))
	runner.Set("storage_last_contact", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal([]string{ns.Id})
	mustCreate(t, app, "platform_config", map[string]any{"scope": "global", "key": "storage.direct_namespaces", "value": json.RawMessage(encoded)})
	mustCreate(t, app, "platform_config", map[string]any{"scope": "global", "key": "storage.domain", "value": "s3.example.com"})
	secret := mustCreate(t, app, "secrets", map[string]any{"namespace": ns.Id, "name": "S3 test", "kind": "s3", "access_key_id": "ac123456789012345678", "secret": "HIGH_ENTROPY_TEST_SECRET"})
	return app, ns, runner, volume, secret
}
func TestStoragePolicyScopeAndRevision(t *testing.T) {
	app, ns, runner, volume, secret := directStorageFixture(t)
	edge := kproxyEdge(t, app)
	policy, err := renderStoragePolicy(app, runner.Id, runner.GetString("storage_instance"), "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Buckets) != 1 || policy.Buckets[0].Id != volume.Id || len(policy.Credentials) != 1 || policy.Credentials[0].NamespaceId != ns.Id || policy.Credentials[0].Secret != "HIGH_ENTROPY_TEST_SECRET" {
		t.Fatal("incomplete scoped policy")
	}
	if policy.ExpiresUnixMs != 0 || len(policy.Revision) != 64 {
		t.Fatal("new state must require acknowledgement")
	}
	again, err := renderStoragePolicy(app, runner.Id, runner.GetString("storage_instance"), "session")
	if err != nil || again.Revision != policy.Revision {
		t.Fatal("non-deterministic policy", err)
	}
	token, err := storageToken(app, runner.Id, runner.GetString("storage_instance"), edge)
	if err != nil || len(policy.Edges) != 1 || policy.Edges[0].Token != token {
		t.Fatal("edge trust mismatch", err)
	}
	oldRevision := policy.Revision
	if err := app.Delete(secret); err != nil {
		t.Fatal(err)
	}
	policy, err = renderStoragePolicy(app, runner.Id, runner.GetString("storage_instance"), "session")
	if err != nil || len(policy.Credentials) != 0 || oldRevision == policy.Revision {
		t.Fatal("revoked key remained", err)
	}
	empty, err := renderStoragePolicy(app, "other-runner", "other-instance", "session")
	if err != nil || len(empty.Credentials) != 0 || len(empty.Buckets) != 0 {
		t.Fatal("cross-runner secret disclosure", err)
	}
	if _, _, _, err := storageActivityResource(app, "credential", secret.GetString("access_key_id")); err != nil {
		t.Fatal("deleted actor binding missing", err)
	}
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.StorageBuckets) != 1 || snap.StorageBuckets[0].EdgeToken != token || snap.StorageExpiresUnixMs < time.Now().UnixMilli() {
		t.Fatal("edge storage route missing")
	}
	storageHost := ns.GetString("slug") + ".s3.example.com"
	needs, err := certificateNeeds(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, n := range needs {
		if n.subject == storageHost {
			found = true
			if n.scope != ns.Id {
				t.Fatal("storage certificate escaped namespace encryption scope")
			}
		}
	}
	if !found {
		t.Fatal("missing storage certificate")
	}

	for _, c := range snap.Certificates {
		if strings.Contains(c.PrivateKeyPem, "HIGH_ENTROPY_TEST_SECRET") {
			t.Fatal("credential in cert")
		}
	}
	// The transport type contains only endpoint-scoped tokens, never S3 credentials.
	encoded, _ := json.Marshal(snap)
	if strings.Contains(string(encoded), "HIGH_ENTROPY_TEST_SECRET") {
		t.Fatal("S3 secret reached edge")
	}
	var _ *storagev1.PolicyState = policy
}
func TestStorageEndpointValidation(t *testing.T) {
	for _, endpoint := range []string{"10.67.67.1:7444", "http://10.67.67.1:7444", "https://10.67.67.1:7444"} {
		if err := storageEndpoint(endpoint, "10.67.67.1"); err != nil {
			t.Fatal(endpoint, err)
		}
	}
	for _, endpoint := range []string{"0.0.0.0:7444", "10.67.67.2:7444", "103.179.44.52:7444", "http://user@10.67.67.1:7444", "http://10.67.67.1:7444/api"} {
		if err := storageEndpoint(endpoint, "10.67.67.1"); err == nil {
			t.Fatal("unsafe endpoint", endpoint)
		}
	}
}

func TestStorageWatchAcknowledgementGatesLease(t *testing.T) {
	app, _, runner, _, secret := directStorageFixture(t)
	p := &Platform{app: app, notifier: newNotifier()}
	p.bindStorageRevision()
	srv := newRunnerServer(p)
	listener := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(srv.serverOptions()...)
	storagev1.RegisterStorageControlServer(gs, &storageControl{p: p})
	go gs.Serve(listener)
	defer gs.Stop()
	conn, err := grpc.NewClient("passthrough:///policy", grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return listener.Dial() }), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	token, err := runner.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ctx = metadata.NewOutgoingContext(ctx, metadata.Pairs("authorization", "Bearer "+token))
	stream, err := storagev1.NewStorageControlClient(conn).Watch(ctx)
	if err != nil {
		t.Fatal(err)
	}
	hello := &storagev1.PolicyAck{Endpoint: runner.GetString("grpc_endpoint"), InstanceId: runner.GetString("storage_instance"), ProtocolVersion: 1}
	if err = stream.Send(hello); err != nil {
		t.Fatal(err)
	}
	pending, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if pending.ExpiresUnixMs != 0 {
		t.Fatal("unacknowledged policy got lease")
	}
	hello.AppliedRevision = pending.Revision
	stream.Send(hello)
	leased, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if leased.Revision != pending.Revision || leased.ExpiresUnixMs <= time.Now().UnixMilli() {
		t.Fatal("acknowledged policy not leased")
	}
	if err = app.Delete(secret); err != nil {
		t.Fatal(err)
	}
	p.notifier.notify()
	revoked, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if len(revoked.Credentials) != 0 || revoked.Revision == leased.Revision || revoked.ExpiresUnixMs != 0 {
		t.Fatal("revocation reused stale authorization")
	}
	hello.AppliedRevision = revoked.Revision
	stream.Send(hello)
	renewed, err := stream.Recv()
	if err != nil || renewed.ExpiresUnixMs <= time.Now().UnixMilli() {
		t.Fatal("new policy not renewed", err)
	}
}
