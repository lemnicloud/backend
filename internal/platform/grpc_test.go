package platform

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

func newRPCApp(t *testing.T) (*tests.TestApp, *Platform) {
	t.Helper()
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	return app, Register(app)
}

func dialRunner(t *testing.T, p *Platform) runnerv1.RunnerClient {
	t.Helper()
	srv := p.runnerRPC()
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(srv.serverOptions()...)
	runnerv1.RegisterRunnerServer(gs, srv)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(func() { gs.Stop(); srv.wg.Wait() })
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return runnerv1.NewRunnerClient(conn)
}

func runnerCtx(t *testing.T, token string) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	if token == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
}

func openSession(t *testing.T, client runnerv1.RunnerClient, token string) (runnerv1.Runner_ConnectClient, *runnerv1.Welcome, *runnerv1.Snapshot) {
	t.Helper()
	stream, err := client.Connect(runnerCtx(t, token))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{
		ProtocolVersions: []uint32{protocolVersionV1}, BootId: "boot",
	}}}); err != nil {
		t.Fatal(err)
	}
	welcomeMsg, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	welcome := welcomeMsg.GetWelcome()
	if welcome == nil || welcome.GetProtocolVersion() != protocolVersionV1 || welcome.GetGeneration() == 0 {
		t.Fatalf("welcome = %+v", welcomeMsg)
	}
	snapMsg, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	snap := snapMsg.GetSnapshot()
	if snap == nil || snap.GetRevision() <= 0 || snap.GetRunner().GetId() == "" {
		t.Fatalf("snapshot = %+v", snapMsg)
	}
	return stream, welcome, snap
}

func TestRunnerServiceShape(t *testing.T) {
	desc := runnerv1.Runner_ServiceDesc
	if len(desc.Methods) != 2 || len(desc.Streams) != 3 {
		t.Fatalf("methods=%d streams=%d", len(desc.Methods), len(desc.Streams))
	}
	for _, m := range desc.Methods {
		if strings.Contains(strings.ToLower(m.MethodName), "call") {
			t.Fatalf("generic method %s", m.MethodName)
		}
	}
}

func TestLoopbackListen(t *testing.T) {
	ok, err := loopbackListen(DefaultGRPCListen)
	if err != nil || !ok {
		t.Fatalf("default %s: ok=%v err=%v", DefaultGRPCListen, ok, err)
	}
	for _, addr := range []string{"127.0.0.1:7443", "[::1]:7443", "localhost:7443"} {
		ok, err := loopbackListen(addr)
		if err != nil || !ok {
			t.Errorf("%s: ok=%v err=%v", addr, ok, err)
		}
	}
	ok, err = loopbackListen("192.0.2.1:7443")
	if err != nil || ok {
		t.Errorf("public address: ok=%v err=%v", ok, err)
	}
	if _, err := loopbackListen("example.com:7443"); err == nil {
		t.Error("a hostname was accepted")
	}
	if _, err := loopbackListen("127.0.0.1"); err == nil {
		t.Error("an address without a port was accepted")
	}
}

func TestGRPCOptionalTLS(t *testing.T) {
	_, p := newRPCApp(t)
	p.SetGRPC(GRPCConfig{Listen: "0.0.0.0:0"})
	if err := p.serveGRPC(); err != nil {
		t.Fatal("plaintext non-loopback listener rejected", err)
	}
	t.Cleanup(p.stopGRPC)
	for _, cfg := range []GRPCConfig{
		{Listen: "127.0.0.1:0", CertFile: "certificate.pem"},
		{Listen: "127.0.0.1:0", KeyFile: "key.pem"},
	} {
		p.SetGRPC(cfg)
		if err := p.serveGRPC(); err == nil {
			t.Fatal("partial TLS configuration accepted")
		}
	}
}

func TestRunnerGRPCEnrollAndAuth(t *testing.T) {
	_, p := newRPCApp(t)
	pool := mustCreate(t, p.app, "runner_pools", map[string]any{"name": "aarch64", "cpu_overcommit": 1, "memory_overcommit": 1})
	mustCreate(t, p.app, "pool_join_tokens", map[string]any{"pool": pool.Id, "token_hash": HashToken("join-me")})
	client := dialRunner(t, p)
	ctx := runnerCtx(t, "")

	_, err := client.Enroll(ctx, &runnerv1.EnrollRequest{Token: "used", Name: "vm1", MachineArch: "aarch64"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad token: %v", err)
	}
	res, err := client.Enroll(ctx, &runnerv1.EnrollRequest{
		Token: "join-me", Name: "vm1", MachineArch: "aarch64", OsVersion: 1501000, CpuCount: 2, MemoryBytes: 1024,
	})
	if err != nil || res.GetSecret() == "" || res.GetRunnerId() == "" {
		t.Fatalf("enroll: %v %+v", err, res)
	}
	_, err = client.Authenticate(ctx, &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "nope"})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("bad secret: %v", err)
	}
	auth, err := client.Authenticate(ctx, &runnerv1.AuthenticateRequest{Name: res.GetName(), Secret: res.GetSecret()})
	if err != nil || auth.GetAccessToken() == "" || auth.GetExpiresUnix() <= time.Now().Unix() {
		t.Fatalf("authenticate: %v %+v", err, auth)
	}

	u, err := newUser(t, p.app, "ada")
	if err != nil {
		t.Fatal(err)
	}
	userToken, err := u.NewAuthToken()
	if err != nil {
		t.Fatal(err)
	}
	stream, err := client.Connect(runnerCtx(t, userToken))
	if err == nil {
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("user token: %v", err)
	}

	bad, err := client.Connect(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{ProtocolVersions: []uint32{2}}}}); err != nil {
		t.Fatal(err)
	}
	_, err = bad.Recv()
	if status.Code(err) != codes.FailedPrecondition {
		t.Fatalf("version: %v", err)
	}
	empty, err := client.Connect(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := empty.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Heartbeat{Heartbeat: &runnerv1.Heartbeat{}}}); err != nil {
		t.Fatal(err)
	}
	_, err = empty.Recv()
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("first message: %v", err)
	}
	transfer, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := transfer.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: "missing", SessionGeneration: 1, Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: "nope",
	}}}); err != nil {
		t.Fatal(err)
	}
	_, err = transfer.Recv()
	if status.Code(err) != codes.Aborted {
		t.Fatalf("transfer: %v", err)
	}
}

func TestRunnerGRPCSession(t *testing.T) {
	app, p := newRPCApp(t)
	svc, rel, runner := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": "zfs.prefix", "scope": "global", "value": "zroot/angelcloud"})
	other := mustCreate(t, app, "runners", map[string]any{"name": "vm2", "pool": runner.GetString("pool"), "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	client := dialRunner(t, p)
	ctx := runnerCtx(t, "")
	auth, err := client.Authenticate(ctx, &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	stream, welcome, snap := openSession(t, client, auth.GetAccessToken())
	if snap.GetRunner().GetId() != runner.Id || snap.GetRunner().GetName() != "vm1" {
		t.Fatalf("runner = %+v", snap.GetRunner())
	}
	if string(snap.GetConfig()["zfs.prefix"]) == "" {
		t.Fatalf("config = %v", snap.GetConfig())
	}
	var cellID string
	for _, cell := range snap.GetCells() {
		if cell.GetEnv()["PORT"] == "3000" && cell.GetId() != "" {
			cellID = cell.GetId()
		}
	}
	if cellID == "" {
		t.Fatalf("snapshot cells = %+v", snap.GetCells())
	}

	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Heartbeat{Heartbeat: &runnerv1.Heartbeat{AppliedRevision: 3}}}); err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_StatusReport{StatusReport: &runnerv1.StatusReport{
		ReportId: "missing", SessionGeneration: welcome.GetGeneration(),
		Body: &runnerv1.StatusReport_Cell{Cell: &runnerv1.CellReport{CellId: "missing", ActualState: runnerv1.CellState_CELL_STATE_RUNNING}},
	}}}); err != nil {
		t.Fatal(err)
	}
	ackMsg, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	ack := ackMsg.GetReportAck()
	if ack == nil || ack.GetAccepted() || ack.GetReason() != runnerv1.ErrorReason_ERROR_REASON_NOT_FOUND {
		t.Fatalf("ack = %+v", ackMsg)
	}
	got, err := app.FindRecordById("runners", runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	if got.GetInt("applied_revision") != 3 || got.GetString("status") != "ready" {
		t.Fatalf("heartbeat applied=%d status=%s", got.GetInt("applied_revision"), got.GetString("status"))
	}

	cells, err := app.FindAllRecords("cells", dbx.HashExp{"id": cellID})
	if err != nil || len(cells) != 1 {
		t.Fatalf("cell: %v %+v", err, cells)
	}
	before := cells[0].GetString("actual_state")
	otherAuth, err := client.Authenticate(ctx, &runnerv1.AuthenticateRequest{Name: other.GetString("name"), Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	otherStream, otherWelcome, _ := openSession(t, client, otherAuth.GetAccessToken())
	if err := otherStream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_StatusReport{StatusReport: &runnerv1.StatusReport{
		ReportId: "foreign", SessionGeneration: otherWelcome.GetGeneration(),
		Body: &runnerv1.StatusReport_Cell{Cell: &runnerv1.CellReport{CellId: cellID, ActualState: runnerv1.CellState_CELL_STATE_FAILED}},
	}}}); err != nil {
		t.Fatal(err)
	}
	foreign, err := otherStream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if foreign.GetReportAck() == nil || foreign.GetReportAck().GetAccepted() {
		t.Fatalf("foreign ack = %+v", foreign)
	}
	cells[0], err = app.FindRecordById("cells", cellID)
	if err != nil {
		t.Fatal(err)
	}
	if cells[0].GetString("actual_state") != before {
		t.Fatalf("foreign report changed the cell to %q", cells[0].GetString("actual_state"))
	}

	errc := make(chan error, 1)
	go func() {
		_, err := stream.Recv()
		errc <- err
	}()
	_, again, _ := openSession(t, client, auth.GetAccessToken())
	if again.GetGeneration() <= welcome.GetGeneration() {
		t.Fatalf("generation = %d, previous %d", again.GetGeneration(), welcome.GetGeneration())
	}
	select {
	case err := <-errc:
		if status.Code(err) == codes.OK {
			t.Fatal("replaced session stayed open")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("replaced session stayed open")
	}
}
