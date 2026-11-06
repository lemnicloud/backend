package platform

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/tests"
	"github.com/pocketbase/pocketbase/tools/types"
)

func signS3(r *http.Request, access, secret string, now time.Time) {
	r.Header.Set("X-Amz-Date", now.UTC().Format("20060102T150405Z"))
	if r.Header.Get("X-Amz-Content-Sha256") == "" {
		r.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
	}
	s := sigV4{
		accessKey: access, region: "us-east-1", signedAt: r.Header.Get("X-Amz-Date"),
		payloadHash: r.Header.Get("X-Amz-Content-Sha256"), signedHeaders: []string{"host", "x-amz-content-sha256", "x-amz-date"},
	}
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+s.signedAt[:8]+"/us-east-1/s3/aws4_request, SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature="+s3Signature(s, r, secret))
}

func signPresign(r *http.Request, access, secret string, now time.Time, expires int) {
	date := now.UTC().Format("20060102T150405Z")
	q := r.URL.Query()
	q.Set("X-Amz-Algorithm", "AWS4-HMAC-SHA256")
	q.Set("X-Amz-Credential", access+"/"+date[:8]+"/us-east-1/s3/aws4_request")
	q.Set("X-Amz-Date", date)
	q.Set("X-Amz-Expires", strconv.Itoa(expires))
	q.Set("X-Amz-SignedHeaders", "host")
	r.URL.RawQuery = q.Encode()
	s := sigV4{
		accessKey: access, region: "us-east-1", signedAt: date, payloadHash: "UNSIGNED-PAYLOAD",
		signedHeaders: []string{"host"}, presigned: true, expires: time.Duration(expires) * time.Second,
	}
	q.Set("X-Amz-Signature", s3Signature(s, r, secret))
	r.URL.RawQuery = q.Encode()
}

func s3Signature(s sigV4, r *http.Request, secret string) string {
	scope := s.signedAt[:8] + "/" + s.region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(s.canonical(r)))
	stringToSign := "AWS4-HMAC-SHA256\n" + s.signedAt + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	key := hmacSHA256([]byte("AWS4"+secret), s.signedAt[:8])
	key = hmacSHA256(key, s.region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	return hex.EncodeToString(hmacSHA256(key, stringToSign))
}

func TestS3(t *testing.T) {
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
	volume := readyVolume(t, app, ns.Id, tierPool(app, tier), "files", true, false)
	readyVolume(t, app, ns.Id, tierPool(app, tier), "off", false, true)
	pending := readyVolume(t, app, ns.Id, tierPool(app, tier), "soon", true, false)
	pending.Set("status", "pending")
	if err = app.Save(pending); err != nil {
		t.Fatal(err)
	}
	otherUser, err := newUser(t, app, "mallory")
	if err != nil {
		t.Fatal(err)
	}
	otherNS, err := app.FindFirstRecordByData("namespaces", "personal_for", otherUser.Id)
	if err != nil {
		t.Fatal(err)
	}
	readyVolume(t, app, otherNS.Id, tierPool(app, tier), "files", true, false)
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	keyRes := jsonRequest(t, srv.URL, "POST", "/api/namespaces/"+ns.Id+"/storage-keys", token, `{"name":"laptop"}`)
	if keyRes.status != 200 || !bytes.Contains(keyRes.body, []byte("secret")) {
		t.Fatalf("create key: %d %s", keyRes.status, keyRes.body)
	}
	var created struct {
		ID     string `json:"id"`
		Access string `json:"access_key_id"`
		Secret string `json:"secret"`
	}
	if err = json.Unmarshal(keyRes.body, &created); err != nil {
		t.Fatal(err)
	}
	listed := jsonRequest(t, srv.URL, "GET", "/api/namespaces/"+ns.Id+"/storage-keys", token, "")
	if listed.status != 200 || bytes.Contains(listed.body, []byte(created.Secret)) {
		t.Fatalf("list leaked or failed: %d %s", listed.status, listed.body)
	}
	if jsonRequest(t, srv.URL, "GET", "/api/namespaces/"+ns.Id+"/storage-keys", userToken(t, app, "mallory"), "").status != 404 {
		t.Fatal("other namespace listed keys")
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
	if res := call("GET", "/files/a", "", false, nil); res.status != 403 {
		t.Fatalf("anonymous private: %d %s", res.status, res.body)
	}
	if res := call("GET", "/files/a", "", false, func(r *http.Request) {
		r.Header.Set("X-Amz-Date", time.Now().UTC().Format("20060102T150405Z"))
		r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=bad/20260101/us-east-1/s3/aws4_request, SignedHeaders=host, Signature=00")
	}); res.status != 403 {
		t.Fatalf("bad signature: %d", res.status)
	}
	if res := call("GET", "/off/a", "", true, nil); !bytes.Contains(res.body, []byte("NoSuchBucket")) {
		t.Fatalf("s3 off: %s", res.body)
	}
	if res := call("GET", "/soon/a", "", true, nil); !bytes.Contains(res.body, []byte("NoSuchBucket")) {
		t.Fatalf("pending: %s", res.body)
	}
	if res := call("GET", "/files/", "", false, nil); res.status != 403 || bytes.Contains(res.body, []byte("index.html")) {
		t.Fatalf("anonymous list: %d %s", res.status, res.body)
	}
	volume.Set("public", true)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	if res := call("PUT", "/files/a", "x", false, nil); res.status != 403 {
		t.Fatalf("anonymous put: %d", res.status)
	}
	if res := call("DELETE", "/files/a", "", false, nil); res.status != 403 {
		t.Fatalf("anonymous delete: %d", res.status)
	}
	otherHost := otherNS.GetString("slug") + ".s3.test"
	if res := call("GET", "/files/a", "", true, func(r *http.Request) { r.Host = otherHost }); res.status != 403 {
		t.Fatalf("other namespace: %d %s", res.status, res.body)
	}
	expired := call("GET", "/files/a", "", false, func(r *http.Request) {
		signPresign(r, created.Access, created.Secret, time.Now().UTC().Add(-8*24*time.Hour), 7*24*3600)
	})
	if expired.status != 403 {
		t.Fatalf("expired presign: %d %s", expired.status, expired.body)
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
	reply := func(op *runnerv1.FileOperation, result *runnerv1.FileResult) {
		t.Helper()
		result.RequestId = op.GetRequestId()
		result.SessionGeneration = welcome.GetGeneration()
		result.Completed = true
		if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_FileResult{FileResult: result}}); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want runnerv1.FileOp) *runnerv1.FileOperation {
		t.Helper()
		return recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool {
			return msg.GetFileOperation().GetOp() == want
		}).GetFileOperation()
	}
	async := func(method, path, body string, extra func(*http.Request)) <-chan fileHTTPResult {
		ch := make(chan fileHTTPResult, 1)
		go func() {
			ch <- call(method, path, body, true, extra)
		}()
		return ch
	}

	buckets := call("GET", "/", "", true, nil)
	if buckets.status != 200 || !bytes.Contains(buckets.body, []byte("<Name>files</Name>")) || bytes.Contains(buckets.body, []byte("<Name>off</Name>")) {
		t.Fatalf("buckets: %d %s", buckets.status, buckets.body)
	}
	done := async("GET", "/files/?delimiter=/", "", nil)
	op := next(runnerv1.FileOp_FILE_OP_LIST)
	reply(op, &runnerv1.FileResult{HttpStatus: 200, Entries: []*runnerv1.FileEntryResult{{Name: "index.html", Type: "file", Size: 3}}})
	res := <-done
	if !bytes.Contains(res.body, []byte("ListBucketResult")) || bytes.Contains(res.body, []byte("<html")) {
		t.Fatalf("list is not the object: %s", res.body)
	}
	if bytes.Contains(res.body, []byte("._angelcloud")) {
		t.Fatal("internal name in list")
	}
	done = async("HEAD", "/files/index.html", "", nil)
	op = next(runnerv1.FileOp_FILE_OP_STAT)
	reply(op, &runnerv1.FileResult{HttpStatus: 200, Content: "file", Size: 3, Etag: "abc"})
	if res = <-done; res.status != 200 || !bytes.Contains(res.body, []byte("")) {
		t.Fatalf("head: %d", res.status)
	}
	done = async("GET", "/files/index.html", "", func(r *http.Request) { r.Header.Set("Range", "bytes=0-1") })
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	if op.GetOffset() != 0 || op.GetLength() != 2 {
		t.Fatalf("range %+v", op)
	}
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
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: 2, Etag: "abc"}}})
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte("in")}}})
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: 2}}})
	if res = <-done; res.status != 206 || string(res.body) != "in" {
		t.Fatalf("get: %d %s", res.status, res.body)
	}
	anon := make(chan fileHTTPResult, 1)
	go func() {
		anon <- call("GET", "/files/index.html", "", false, nil)
	}()
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	down, _ = client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_DOWNLOAD, Nonce: op.GetNonce(),
	}}})
	_, _ = down.Recv()
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Header{Header: &runnerv1.TransferHeader{Size: 3, Etag: "abc"}}})
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Chunk{Chunk: &runnerv1.TransferChunk{Data: []byte("idx")}}})
	_ = down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_End{End: &runnerv1.TransferEnd{TotalBytes: 3}}})
	if res = <-anon; res.status != 200 || string(res.body) != "idx" {
		t.Fatalf("public get: %d %s", res.status, res.body)
	}
	done = async("PUT", "/files/a/b", "hello", nil)
	op = next(runnerv1.FileOp_FILE_OP_UPLOAD)
	if !op.GetParents() {
		t.Fatal("put did not create parents")
	}
	up, err := client.Transfer(runnerCtx(t, auth.GetAccessToken()))
	if err != nil {
		t.Fatal(err)
	}
	_ = up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Attach{Attach: &runnerv1.TransferAttach{
		RequestId: op.GetRequestId(), SessionGeneration: welcome.GetGeneration(),
		Direction: runnerv1.TransferDirection_TRANSFER_DIRECTION_UPLOAD, Nonce: op.GetNonce(),
	}}})
	_, _ = up.Recv()
	for {
		msg, err := up.Recv()
		if err != nil {
			t.Fatal(err)
		}
		if msg.GetEnd() != nil {
			break
		}
	}
	_ = up.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{RequestId: op.GetRequestId(), Ok: true, Etag: "etag1"}}})
	if res = <-done; res.status != 200 {
		t.Fatalf("put: %d %s", res.status, res.body)
	}
	done = async("DELETE", "/files/a/b", "", nil)
	reply(next(runnerv1.FileOp_FILE_OP_DELETE), &runnerv1.FileResult{HttpStatus: 200})
	if res = <-done; res.status != 204 {
		t.Fatalf("delete: %d", res.status)
	}
	done = async("POST", "/files/?delete", `<Delete><Object><Key>a</Key></Object></Delete>`, nil)
	op = next(runnerv1.FileOp_FILE_OP_DELETE_MANY)
	if len(op.GetPaths()) != 1 {
		t.Fatalf("bulk %#v", op.GetPaths())
	}
	reply(op, &runnerv1.FileResult{HttpStatus: 200})
	if res = <-done; !bytes.Contains(res.body, []byte("DeleteResult")) {
		t.Fatalf("bulk: %s", res.body)
	}
	done = async("PUT", "/files/copy", "", func(r *http.Request) { r.Header.Set("X-Amz-Copy-Source", "/files/a") })
	reply(next(runnerv1.FileOp_FILE_OP_COPY), &runnerv1.FileResult{HttpStatus: 200, Etag: "copy"})
	if res = <-done; !bytes.Contains(res.body, []byte("copy")) {
		t.Fatalf("copy: %s", res.body)
	}
	done = async("POST", "/files/multi?uploads", "", nil)
	reply(next(runnerv1.FileOp_FILE_OP_MULTIPART_CREATE), &runnerv1.FileResult{HttpStatus: 200, UploadId: "up1"})
	if res = <-done; !bytes.Contains(res.body, []byte("up1")) {
		t.Fatalf("create multipart: %s", res.body)
	}
	done = async("DELETE", "/files/multi?uploadId=up1", "", nil)
	reply(next(runnerv1.FileOp_FILE_OP_ABORT), &runnerv1.FileResult{HttpStatus: 200})
	if res = <-done; res.status != 204 {
		t.Fatalf("abort: %d %s", res.status, res.body)
	}
	done = async("GET", "/files/._angelcloud-storage/x", "", nil)
	op = next(runnerv1.FileOp_FILE_OP_DOWNLOAD)
	down, err = client.Transfer(runnerCtx(t, auth.GetAccessToken()))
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
	if err := down.Send(&runnerv1.TransferRunner{Body: &runnerv1.TransferRunner_Result{Result: &runnerv1.TransferResult{
		RequestId: op.GetRequestId(), Ok: false, Reason: runnerv1.ErrorReason_ERROR_REASON_NOT_FOUND, Message: "missing",
	}}}); err != nil {
		t.Fatal(err)
	}
	if res = <-done; !bytes.Contains(res.body, []byte("NoSuchKey")) {
		t.Fatalf("hidden: %s", res.body)
	}
	if res = jsonRequest(t, srv.URL, "DELETE", "/api/namespaces/"+ns.Id+"/storage-keys/"+created.ID, token, ""); res.status != 204 {
		t.Fatalf("revoke: %d %s", res.status, res.body)
	}
	if res = call("GET", "/files/a", "", true, nil); res.status != 403 {
		t.Fatalf("revoked key: %d", res.status)
	}
}

func readyVolume(t *testing.T, app *tests.TestApp, namespace, pool, name string, s3, public bool) *core.Record {
	t.Helper()
	volume := mustCreate(t, app, "volumes", map[string]any{"namespace": namespace, "pool": pool, "name": name, "size_mb": 1024, "s3": s3, "public": public})
	volume, err := app.FindRecordById("volumes", volume.Id)
	if err != nil {
		t.Fatal(err)
	}
	volume.Set("status", "ready")
	volume.Set("s3", s3)
	volume.Set("public", public)
	if err = app.Save(volume); err != nil {
		t.Fatal(err)
	}
	return volume
}

func jsonRequest(t *testing.T, base, method, path, token, body string) fileHTTPResult {
	t.Helper()
	req, err := http.NewRequest(method, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return fileHTTPResult{resp.StatusCode, b, nil}
}
