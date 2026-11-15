package platform

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func signedStorageMetadata(edge, host, access, secret string) *edgev1.StorageListRequest {
	date := time.Now().UTC().Format("20060102T150405Z")
	canonical := "GET\n/\n\nhost:" + host + "\nx-amz-content-sha256:UNSIGNED-PAYLOAD\nx-amz-date:" + date + "\n\nhost;x-amz-content-sha256;x-amz-date\nUNSIGNED-PAYLOAD"
	digest := sha256.Sum256([]byte(canonical))
	scope := date[:8] + "/us-east-1/s3/aws4_request"
	sign := func(key []byte, value string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(value))
		return h.Sum(nil)
	}
	key := sign([]byte("AWS4"+secret), date[:8])
	key = sign(key, "us-east-1")
	key = sign(key, "s3")
	key = sign(key, "aws4_request")
	signature := hex.EncodeToString(sign(key, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+hex.EncodeToString(digest[:])))
	return &edgev1.StorageListRequest{EdgeId: edge, Method: "GET", Authority: host, EscapedPath: "/", Headers: []*edgev1.StorageListHeader{
		{Name: "Authorization", Values: []string{"AWS4-HMAC-SHA256 Credential=" + access + "/" + scope + ", SignedHeaders=host;x-amz-content-sha256;x-amz-date, Signature=" + signature}},
		{Name: "X-Amz-Date", Values: []string{date}},
		{Name: "X-Amz-Content-Sha256", Values: []string{"UNSIGNED-PAYLOAD"}},
	}}
}

func TestStorageMetadataRemainsAuthenticatedAndNamespaceScoped(t *testing.T) {
	app, ns, _, volume, secret := directStorageFixture(t)
	edge := kproxyEdge(t, app)
	server := &edgeServer{p: &Platform{app: app}}
	request := signedStorageMetadata(edge.Id, ns.GetString("slug")+".s3.example.com", secret.GetString("access_key_id"), "HIGH_ENTROPY_TEST_SECRET")
	if _, err := server.ListStorageBuckets(context.Background(), request); status.Code(err) != codes.Unauthenticated {
		t.Fatal("unauthenticated edge accepted", err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+strings.Repeat("test-token-", 4)))
	result, err := server.ListStorageBuckets(ctx, request)
	if err != nil || result.GetStatus() != 200 || result.NamespaceId != ns.Id || len(result.Buckets) != 1 || result.Buckets[0].Name != volume.GetString("name") {
		t.Fatal("metadata unavailable", err)
	}
	request.EscapedPath = "/objects/key"
	if result, err = server.ListStorageBuckets(ctx, request); err != nil || result.GetStatus() != 400 {
		t.Fatal("metadata RPC accepted an object path", err)
	}
	request.EscapedPath = "/"
	request.Headers[0].Values[0] += "0"
	if result, err = server.ListStorageBuckets(ctx, request); err != nil || result.GetStatus() != 403 {
		t.Fatal("invalid signature accepted", err)
	}
	other := mustCreate(t, app, "namespaces", map[string]any{"slug": "other-storage", "kind": "shared"})
	config, _ := app.FindFirstRecordByData("platform_config", "key", "storage.direct_namespaces")
	enabled, _ := json.Marshal([]string{ns.Id, other.Id})
	config.Set("value", json.RawMessage(enabled))
	if err = app.Save(config); err != nil {
		t.Fatal(err)
	}
	cross := signedStorageMetadata(edge.Id, other.GetString("slug")+".s3.example.com", secret.GetString("access_key_id"), "HIGH_ENTROPY_TEST_SECRET")
	if result, err = server.ListStorageBuckets(ctx, cross); err != nil || result.GetStatus() != 403 {
		t.Fatal("cross-namespace credential accepted", err)
	}
	if err = app.Delete(secret); err != nil {
		t.Fatal(err)
	}
	request = signedStorageMetadata(edge.Id, ns.GetString("slug")+".s3.example.com", secret.GetString("access_key_id"), "HIGH_ENTROPY_TEST_SECRET")
	if result, err = server.ListStorageBuckets(ctx, request); err != nil || result.GetStatus() != 403 {
		t.Fatal("revoked credential remained cached", err)
	}
	events, err := app.CountRecords("activity_events")
	if err != nil || events != 0 {
		t.Fatal("metadata reads or denied probes emitted activity", err)
	}
}

func TestBackendDoesNotServeS3HTTP(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, storageDomainKey, "s3.test")
	server := serveApp(t, app)
	for path, want := range map[string]int{"/bucket/object": 404, "/api/health": 200} {
		request, _ := http.NewRequest("GET", server.URL+path, nil)
		request.Host = "tenant.s3.test"
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != want || strings.Contains(string(body), "NoSuchBucket") || strings.Contains(string(body), "<Error>") {
			t.Fatalf("backend still intercepts S3 hosts: %s status=%d error=%v", path, response.StatusCode, err)
		}
	}
}
