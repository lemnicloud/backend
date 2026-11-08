package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func TestS3Overdrawn(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err = app.Save(runner); err != nil {
		t.Fatal(err)
	}
	mustCreate(t, app, "platform_config", map[string]any{"key": "storage.domain", "scope": "global", "value": "s3.test"})
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	readyVolume(t, app, ns.Id, tierPool(app, tier), "files", true, true)
	ns.Set("credits", -1)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	keyRes := jsonRequest(t, srv.URL, "POST", "/api/namespaces/"+ns.Id+"/secrets", token, `{"kind":"s3","name":"laptop"}`)
	if keyRes.status != 200 {
		t.Fatalf("create key: %d %s", keyRes.status, keyRes.body)
	}
	var created struct {
		Access string `json:"access_key_id"`
		Secret string `json:"secret"`
	}
	if err = json.Unmarshal(keyRes.body, &created); err != nil {
		t.Fatal(err)
	}
	host := ns.GetString("slug") + ".s3.test"
	call := func(method, path, body string, sign bool, extra func(*http.Request)) fileHTTPResult {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		if extra != nil {
			extra(req)
		}
		if sign {
			signS3(req, created.Access, created.Secret, time.Now().UTC())
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return fileHTTPResult{resp.StatusCode, b, nil}
	}
	denied := func(res fileHTTPResult) {
		t.Helper()
		if res.status != 403 || !bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
			t.Fatalf("want out of credits, got %d %s", res.status, res.body)
		}
	}
	// Listing and deleting still work, so an overdrawn namespace can bring its storage down. No
	// runner is connected yet, so they get as far as the runner.
	allowed := func(res fileHTTPResult) {
		t.Helper()
		if bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
			t.Fatalf("want allowed, got %d %s", res.status, res.body)
		}
	}
	if res := call("GET", "/", "", true, nil); res.status != 200 || !bytes.Contains(res.body, []byte("<Name>files</Name>")) {
		t.Fatalf("list buckets: %d %s", res.status, res.body)
	}
	allowed(call("GET", "/files", "", true, nil))
	allowed(call("HEAD", "/files/a", "", true, nil))
	allowed(call("DELETE", "/files/a", "", true, nil))
	allowed(call("POST", "/files?delete", `<Delete><Object><Key>a</Key></Object></Delete>`, true, nil))
	allowed(call("DELETE", "/files/a?uploadId=up", "", true, nil))
	allowed(call("GET", "/files/a?uploadId=up", "", true, nil))
	allowed(call("GET", "/files?uploads", "", true, nil))

	denied(call("PUT", "/files/a", "hello", true, nil))
	denied(call("GET", "/files/a", "", false, nil))
	denied(call("GET", "/files/a", "", true, nil))
	denied(call("POST", "/files/a?uploads", "", true, nil))
	denied(call("PUT", "/files/a?uploadId=up&partNumber=1", "hello", true, nil))
	denied(call("POST", "/files/a?uploadId=up", `<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"e"</ETag></Part></CompleteMultipartUpload>`, true, nil))
	denied(call("PUT", "/files/b", "", true, func(r *http.Request) { r.Header.Set("X-Amz-Copy-Source", "/files/a") }))
	denied(call("PUT", "/files/b?uploadId=up&partNumber=1", "", true, func(r *http.Request) { r.Header.Set("X-Amz-Copy-Source", "/files/a") }))
	if res := call("GET", "/missing/a", "", true, nil); !bytes.Contains(res.body, []byte("NoSuchBucket")) || bytes.Contains(res.body, []byte(namespaceOverdrawnMessage)) {
		t.Fatalf("missing bucket: %d %s", res.status, res.body)
	}
	if res := call("GET", "/", "", false, func(r *http.Request) {
		r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=bad/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=00")
	}); !bytes.Contains(res.body, []byte("SignatureDoesNotMatch")) {
		t.Fatalf("bad signature: %d %s", res.status, res.body)
	}

	ns, err = app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("kind", "system")
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if res := call("GET", "/", "", true, nil); res.status != 200 || !bytes.Contains(res.body, []byte("<Name>files</Name>")) {
		t.Fatalf("system namespace: %d %s", res.status, res.body)
	}
	ns, err = app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("kind", "personal")
	ns.Set("credits", 0)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}

	client := dialRunner(t, p)
	auth, err := client.Authenticate(context.Background(), &runnerv1.AuthenticateRequest{Name: "vm1", Secret: "0123456789abcdef"})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stream, err := client.Connect(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{ProtocolVersions: []uint32{1}}}}); err != nil {
		t.Fatal(err)
	}
	welcome := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetWelcome() != nil }).GetWelcome()
	_ = recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetSnapshot() != nil })
	next := func(want runnerv1.FileOp) *runnerv1.FileOperation {
		t.Helper()
		return recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == want
		}).GetFileOperation()
	}
	async := func(method, path, body string) <-chan fileHTTPResult {
		ch := make(chan fileHTTPResult, 1)
		go func() { ch <- call(method, path, body, true, nil) }()
		return ch
	}
	done := async("PUT", "/files/a", "hello")
	op := next(runnerv1.FileOp_FILE_OP_UPLOAD)
	up, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := up.Recv(); err != nil {
		t.Fatal(err)
	}
	for {
		msg, err := up.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if msg.GetEnd() != nil {
			break
		}
	}
	if err := up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
		RequestId: op.GetRequestId(), Ok: true, Etag: "etag",
	}}}); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.status != 200 {
		t.Fatalf("put at zero: %d %s", res.status, res.body)
	}
	done = async("GET", "/files/a", "")
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	down, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD, Nonce: op.GetNonce(),
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := down.Recv(); err != nil {
		t.Fatal(err)
	}
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: 5, Etag: "abc"}}}); err != nil {
		t.Fatal(err)
	}
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte("hello")}}}); err != nil {
		t.Fatal(err)
	}
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: 5}}}); err != nil {
		t.Fatal(err)
	}
	if res := <-done; res.status != 200 || string(res.body) != "hello" {
		t.Fatalf("get at zero: %d %s", res.status, res.body)
	}

	// Staged at zero, then overdrawn before the runner picks the transfer up.
	done = async("PUT", "/files/b", "hello")
	op = next(runnerv1.FileOp_FILE_OP_UPLOAD)
	ns, err = app.FindRecordById("namespaces", ns.Id)
	if err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", -1)
	if err = app.Save(ns); err != nil {
		t.Fatal(err)
	}
	late, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	if err := late.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
	}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := late.Recv(); err == nil {
		t.Fatal("transfer attached for an overdrawn namespace")
	}
	denied(<-done)
}
