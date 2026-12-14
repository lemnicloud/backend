package platform

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/caddyserver/certmagic"
	"github.com/coder/websocket"
	"github.com/libdns/cloudflare"
	"github.com/mholt/acmez/v3/acme"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func kproxyEdge(t *testing.T, app core.App) *core.Record {
	t.Helper()
	token := strings.Repeat("test-token-", 4)
	hash := sha256.Sum256([]byte(token))
	return mustCreate(t, app, "edges", map[string]any{"name": "kproxy-test", "token_hash": hex.EncodeToString(hash[:])})
}
func TestKproxyAuthenticationAndStatus(t *testing.T) {
	app, _, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	s := &edgeServer{p: &Platform{app: app}}
	if _, err := s.authenticate(context.Background(), edge.Id); status.Code(err) != codes.Unauthenticated {
		t.Fatal(err)
	}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+strings.Repeat("test-token-", 4)))
	if _, err := s.authenticate(ctx, edge.Id); err != nil {
		t.Fatal(err)
	}
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(ctx, &edgev1.ReportRequest{EdgeId: edge.Id, Revision: snap.Revision}); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("edges", edge.Id)
	if fresh.GetString("applied_config") != snap.Revision {
		t.Fatal("acknowledgement missing")
	}
	edge.Set("token_hash", strings.Repeat("0", 64))
	if err = app.Save(edge); err != nil {
		t.Fatal(err)
	}
	if _, err = s.authenticate(ctx, edge.Id); status.Code(err) != codes.Unauthenticated {
		t.Fatal("revoked token accepted")
	}
}
func TestKproxyIgnoresEdgeConfigsAndUsesDeployedPorts(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("additional_ports", []additionalPort{{Slot: 2, Port: 9090}})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	config := mustCreate(t, app, "edge_configs", map[string]any{"name": "ignored", "config": map[string]any{"handler": "static_response", "body": "MUST_NOT_APPEAR"}})
	svc.Set("edge_configs", []string{config.Id})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	runner := firstRecordID(t, app, "runners")
	rel := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready", "runner": runner, "port": 4000, "additional_ports": []additionalPort{{Slot: 2, Port: 9091}}})
	cell := mustCreate(t, app, "cells", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "slot": 2, "desired_state": "running", "runner": runner, "release": rel.Id, "tier": svc.GetString("tier")})
	setCellState(t, app, cell, "running", "100.96.1.5")
	mustCreate(t, app, "service_routes", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "target": svc.Id, "path": "/metrics", "target_port": 2})
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(snap)
	if strings.Contains(string(raw), "MUST_NOT_APPEAR") {
		t.Fatal("edge config was applied")
	}
	found := false
	for _, r := range snap.Routes {
		if r.Path == "/metrics" {
			found = true
			if strings.Join(r.Upstreams, ",") != "100.96.1.5:9091" {
				t.Fatalf("desired port used: %v", r.Upstreams)
			}
		}
	}
	if !found {
		t.Fatal("route missing")
	}
	again, _ := renderKproxySnapshot(app, edge)
	if again.Revision != snap.Revision {
		t.Fatal("unstable configuration revision")
	}
}
func TestKproxyEncryptedAssets(t *testing.T) {
	app, svc, _ := domainFixture(t)
	scope := svc.GetString("namespace")
	storage := edgeAssetStorage{app, scope}
	ctx := context.Background()
	value := []byte("PRIVATE_CERTIFICATE_CANARY")
	if err := storage.Store(ctx, "certificates/a.key", value); err != nil {
		t.Fatal(err)
	}
	rows, _ := storage.rows()
	if len(rows) != 1 || strings.Contains(rows[0].GetString("ciphertext"), string(value)) {
		t.Fatal("unencrypted asset")
	}
	out, err := storage.Load(ctx, "certificates/a.key")
	if err != nil || string(out) != string(value) {
		t.Fatalf("roundtrip: %s %v", out, err)
	}
	if !storage.Exists(ctx, "certificates") {
		t.Fatal("directory not found")
	}
	keys, err := storage.List(ctx, "", false)
	if err != nil || len(keys) != 1 || keys[0] != "certificates" {
		t.Fatalf("listing %v %v", keys, err)
	}
	// Additional authenticated data prevents a stored value being moved to another path.
	rows[0].Set("path", "certificates/b.key")
	if err = app.Save(rows[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = storage.Load(ctx, "certificates/b.key"); err == nil {
		t.Fatal("moved ciphertext decrypted")
	}
	if err = storage.Delete(ctx, "certificates"); err != nil || storage.Exists(ctx, "certificates") {
		t.Fatal("delete failed", err)
	}
}
func TestKproxyUploadedMaterialUsesNamespaceKey(t *testing.T) {
	app, _, d := domainFixture(t)
	for _, field := range []string{"certificate_pem", "certificate_key_encrypted"} {
		encrypted, err := encryptDomainMaterial(app, d.Id, field, "CANARY")
		if err != nil {
			t.Fatal(err)
		}
		value, err := decryptDomainMaterial(app, d.Id, field, encrypted)
		if err != nil || value != "CANARY" {
			t.Fatal("roundtrip failed", err)
		}
		if _, err = decryptDomainMaterial(app, d.Id, field+"other", encrypted); err == nil {
			t.Fatal("cross-field decryption")
		}
	}
}
func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	address := l.Addr().String()
	l.Close()
	return address
}

// Optional real-process interoperability check. The same test can execute a
// FreeBSD binary through an SSH wrapper supplied as KPROXY_TEST_BINARY.
func TestKproxyEndToEnd(t *testing.T) {
	binary := os.Getenv("KPROXY_TEST_BINARY")
	if binary == "" {
		t.Skip("set KPROXY_TEST_BINARY to the built proxy")
	}
	app, svc, custom := domainFixture(t)
	edge := kproxyEdge(t, app)
	// Platform names use the namespace wildcard, which needs a DNS provider. HTTP-01 is
	// only for custom domains, so the challenge checks use an active one.
	edge.Set("dns_provider", "cloudflare")
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	custom.Set("verification_method", "txt")
	custom.Set("verified_at", types.NowDateTime())
	if err := app.Save(custom); err != nil {
		t.Fatal(err)
	}
	challengeHost := custom.GetString("hostname")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/security-echo" {
			for key := range r.Header {
				if strings.HasPrefix(strings.ToLower(key), "x-crowdsec-") {
					w.WriteHeader(500)
					return
				}
			}
			body, err := io.ReadAll(r.Body)
			w.Header().Set("X-Received-Bytes", fmt.Sprint(len(body)))
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			if err != nil {
				w.WriteHeader(500)
			}
			w.Write(body)
			return
		}
		if r.URL.Path == "/security-upstream-forbidden" {
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(403)
			io.WriteString(w, "application-forbidden")
			return
		}
		if r.URL.Path == "/cookies" {
			value := func(name string) string {
				cookie, err := r.Cookie(name)
				if err != nil {
					return "missing"
				}
				return cookie.Value
			}
			http.SetCookie(w, &http.Cookie{Name: "one", Value: "RESPONSE_COOKIE_CANARY", Path: "/", HttpOnly: true})
			http.SetCookie(w, &http.Cookie{Name: "two", Value: "RESPONSE_COOKIE_CANARY", Path: "/", HttpOnly: true})
			fmt.Fprintf(w, "fields=%d session=%s test=%s", len(r.Header.Values("Cookie")), value("session"), value("wordpress_test_cookie"))
			return
		}
		if r.URL.Path == "/ws" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			kind, body, err := conn.Read(r.Context())
			if err == nil {
				conn.Write(r.Context(), kind, body)
			}
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Via", "upstream")
		if r.URL.Path == "/stream" {
			w.Write([]byte("first\n"))
			w.(http.Flusher).Flush()
			time.Sleep(350 * time.Millisecond)
			w.Write([]byte("last\n"))
			return
		}
		body := fmt.Sprintf("real=%s service=%s path=%s %s", r.Header.Get("X-Real-IP"), r.Header.Get("X-Angel-Service-Id"), r.URL.String(), strings.Repeat("body ", 400))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		io.WriteString(w, body)
	}))
	defer upstream.Close()
	address := strings.TrimPrefix(upstream.URL, "http://")
	_, port, _ := net.SplitHostPort(address)
	runner := firstRecordID(t, app, "runners")
	rel := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready", "runner": runner, "port": port})
	cell := mustCreate(t, app, "cells", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "slot": 2, "desired_state": "running", "runner": runner, "release": rel.Id, "tier": svc.GetString("tier")})
	setCellState(t, app, cell, "running", "127.0.0.1")
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	host := serviceHost(svc.GetString("name"), ns.GetString("slug"), "apps.example.com")
	wildcard := "*." + ns.GetString("slug") + ".apps.example.com"
	// The HTTP/3 challenge request also needs a certificate for the custom host.
	storage := edgeAssetStorage{app, ns.Id}
	var chain string
	for _, subject := range []string{wildcard, challengeHost} {
		cert, key := testCertificate(t, []string{subject}, time.Now().Add(time.Hour))
		chain += cert
		safe := certmagic.StorageKeys.Safe(subject)
		prefix := "certificates/test/" + safe + "/" + safe
		if err := storage.Store(context.Background(), prefix+".crt", []byte(cert)); err != nil {
			t.Fatal(err)
		}
		if err := storage.Store(context.Background(), prefix+".key", []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	edgev1.RegisterEdgeServer(server, &edgeServer{p: &Platform{app: app}, challengeLookup: func(name string) (certmagic.Challenge, bool) {
		return certmagic.Challenge{Challenge: acme.Challenge{Type: "http-01", Token: "test-acme-token", KeyAuthorization: "test-acme-token.thumbprint"}}, name == challengeHost
	}})
	go server.Serve(listener)
	defer server.Stop()
	httpAddr, tlsAddr, bridgeAddr, adminAddr := freeAddress(t), freeAddress(t), freeAddress(t), freeAddress(t)
	log, err := os.CreateTemp(t.TempDir(), "access-*.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	var ipBanned atomic.Bool
	lapi := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Api-Key") != "bouncer-key-canary" {
			w.WriteHeader(401)
			return
		}
		if ipBanned.Load() {
			io.WriteString(w, `{"new":[{"id":1,"scope":"Ip","value":"127.0.0.1","type":"ban","duration":"1h"}]}`)
		} else {
			io.WriteString(w, `{"deleted":[{"id":1}]}`)
		}
	}))
	defer lapi.Close()
	appsec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Crowdsec-Appsec-Api-Key") != "bouncer-key-canary" || r.Header.Get("X-Crowdsec-Appsec-Ip") != "127.0.0.1" || r.Header.Get("X-Crowdsec-Appsec-Host") != host {
			w.WriteHeader(401)
			return
		}
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(r.Header.Get("X-Crowdsec-Appsec-Uri"), "/security-error") {
			w.WriteHeader(500)
			return
		}
		if strings.Contains(r.Header.Get("X-Crowdsec-Appsec-Uri"), "/security-block") || bytes.Contains(body, []byte("attack_canary")) {
			w.WriteHeader(403)
			io.WriteString(w, `{"action":"ban","http_status":403}`)
			return
		}
		io.WriteString(w, `{"action":"allow"}`)
	}))
	defer appsec.Close()
	cmd := exec.Command(binary, "--backend", "http://"+listener.Addr().String(), "--edge-id", edge.Id, "--http", httpAddr, "--https", tlsAddr, "--quic", tlsAddr, "--bridge", bridgeAddr, "--admin", adminAddr)
	cmd.Env = append(os.Environ(), "KPROXY_TOKEN="+strings.Repeat("test-token-", 4), "KPROXY_CROWDSEC_KEY=bouncer-key-canary", "KPROXY_CROWDSEC_LAPI="+lapi.URL, "KPROXY_CROWDSEC_APPSEC="+appsec.URL, "KPROXY_CROWDSEC_POLL_SECONDS=1")
	cmd.Stdout = log
	cmd.Stderr = log
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}()
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := http.Get("http://" + adminAddr)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				break
			}
		}
		if time.Now().After(deadline) {
			body, _ := os.ReadFile(log.Name())
			t.Fatalf("proxy not ready: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(path, hostname string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest("GET", "http://"+httpAddr+path, nil)
		req.Host = hostname
		req.Header.Set("X-Real-IP", "6.6.6.6")
		req.Header.Set("X-Forwarded-For", "6.6.6.6")
		req.Header.Set("Cookie", "DO_NOT_LOG_THIS")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := request("/", host)
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(body), "real=127.0.0.1 service="+svc.Id) || res.Header.Get("Server") != "angelcloud" || res.Header.Get("Via") != "" {
		t.Fatalf("upstream: %d %s %v", res.StatusCode, body, res.Header)
	}
	for _, encoding := range []string{"gzip", "br", "zstd"} {
		req, _ := http.NewRequest("GET", "http://"+httpAddr+"/", nil)
		req.Host = host
		req.Header.Set("Accept-Encoding", encoding)
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if response.Header.Get("Content-Encoding") != encoding {
			t.Fatalf("%s not applied: %v", encoding, response.Header)
		}
		var decoded []byte
		if encoding == "gzip" {
			reader, err := gzip.NewReader(response.Body)
			if err != nil {
				t.Fatal(err)
			}
			decoded, err = io.ReadAll(reader)
			if err != nil {
				t.Fatal(err)
			}
			reader.Close()
		} else {
			decoded, err = io.ReadAll(response.Body)
			if err != nil || len(decoded) >= len(body) {
				t.Fatal("compression ineffective", encoding, err)
			}
		}
		response.Body.Close()
		if encoding == "gzip" && !strings.Contains(string(decoded), "real=127.0.0.1") {
			t.Fatal("gzip body corrupted")
		}
	}
	wsClient := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", httpAddr)
	}}}
	ws, _, err := websocket.Dial(context.Background(), "ws://"+host+"/ws", &websocket.DialOptions{HTTPClient: wsClient})
	if err != nil {
		t.Fatal("WebSocket", err)
	}
	if err = ws.Write(context.Background(), websocket.MessageText, []byte("echo")); err != nil {
		t.Fatal(err)
	}
	_, echo, err := ws.Read(context.Background())
	ws.CloseNow()
	if err != nil || string(echo) != "echo" {
		t.Fatal("WebSocket echo", err)
	}
	res = request("/", "unknown.example.com")
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 404 || !strings.Contains(string(body), "<!doctype html>") {
		t.Fatal("404 page missing")
	}
	res = request("/.well-known/secret.txt", host)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("secret missing")
	}
	start := time.Now()
	res = request("/stream", host)
	buf := make([]byte, 6)
	io.ReadFull(res.Body, buf)
	if time.Since(start) > 300*time.Millisecond || string(buf) != "first\n" {
		t.Fatal("stream buffered")
	}
	res.Body.Close()
	tlsClient := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host}, ForceAttemptHTTP2: true}, Timeout: 5 * time.Second}
	req, _ := http.NewRequest("GET", "https://"+tlsAddr+"/h2-check?key=value", nil)
	req.Host = host
	res, err = tlsClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.ProtoMajor != 2 || !strings.Contains(string(body), "path=/h2-check?key=value ") {
		t.Fatalf("HTTP/2 request target: %s %s", res.Proto, body)
	}
	if res.Header.Get("Strict-Transport-Security") != "max-age=15768000; preload" || res.Header.Get("Alt-Svc") == "" {
		t.Fatal("HTTPS defaults missing")
	}
	if res.TLS == nil || res.TLS.CurveID != tls.X25519MLKEM768 {
		t.Fatalf("HTTPS must prefer post-quantum key exchange: %+v", res.TLS)
	}
	for _, classical := range []struct {
		name    string
		curve   tls.CurveID
		version uint16
	}{{"X25519", tls.X25519, tls.VersionTLS13}, {"P-256", tls.CurveP256, tls.VersionTLS13}, {"TLS 1.2", tls.CurveP256, tls.VersionTLS12}} {
		client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true, ServerName: host, CurvePreferences: []tls.CurveID{classical.curve}, MinVersion: classical.version, MaxVersion: classical.version}}, Timeout: 5 * time.Second}
		req, _ := http.NewRequest("GET", "https://"+tlsAddr+"/cookies", nil)
		req.Host = host
		res, err := client.Do(req)
		if err != nil {
			t.Fatalf("classical %s fallback: %v", classical.name, err)
		}
		res.Body.Close()
		if res.TLS.CurveID != classical.curve {
			t.Fatalf("classical %s fallback negotiated %v", classical.name, res.TLS.CurveID)
		}
	}
	cookieBody := "fields=1 session=DO_NOT_LOG_THIS test=WP-Cookie-check"
	for _, tc := range []struct {
		name, address string
		client        *http.Client
		protocol      int
	}{{"HTTP/1.1", "http://" + httpAddr, client, 1}, {"HTTP/2", "https://" + tlsAddr, tlsClient, 2}} {
		req, _ := http.NewRequest("GET", tc.address+"/cookies", nil)
		req.Host = host
		req.Header.Add("Cookie", "session=DO_NOT_LOG_THIS")
		req.Header.Add("Cookie", "wordpress_test_cookie=WP-Cookie-check")
		response, err := tc.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.ProtoMajor != tc.protocol || string(body) != cookieBody {
			t.Fatalf("%s split Cookie forwarding: %s", tc.name, body)
		}
		if len(response.Header.Values("Set-Cookie")) != 2 {
			t.Fatalf("%s merged response Set-Cookie fields", tc.name)
		}
	}
	if h3 := os.Getenv("KPROXY_H3_TEST_BINARY"); h3 != "" {
		ca := filepath.Join(t.TempDir(), "ca.pem")
		os.WriteFile(ca, []byte(chain), 0600)
		output, err := exec.Command(h3, tlsAddr, host, "/", ca).CombinedOutput()
		if err != nil || !strings.Contains(string(output), "real=127.0.0.1") {
			t.Fatalf("HTTP/3: %s %v", output, err)
		}
		// Offering a single group proves the handshake negotiated it.
		for _, group := range []string{"X25519MLKEM768", "X25519", "secp256r1"} {
			output, err = exec.Command(h3, tlsAddr, host, "/", ca, "--kx", group).CombinedOutput()
			if err != nil || !strings.Contains(string(output), "real=127.0.0.1") {
				t.Fatalf("HTTP/3 with only %s: %s %v", group, output, err)
			}
		}
		output, err = exec.Command(h3, tlsAddr, challengeHost, "/.well-known/acme-challenge/test-acme-token", ca).CombinedOutput()
		if err != nil || string(output) != "test-acme-token.thumbprint" {
			t.Fatalf("HTTP/3 gRPC challenge: %s %v", output, err)
		}
		output, err = exec.Command(h3, tlsAddr, host, "/cookies", ca, "session=DO_NOT_LOG_THIS", "wordpress_test_cookie=WP-Cookie-check").CombinedOutput()
		if err != nil || string(output) != cookieBody {
			t.Fatalf("HTTP/3 split Cookie forwarding: %s %v", output, err)
		}
	}
	mustCreate(t, app, "service_routes", map[string]any{"namespace": ns.Id, "service": svc.Id, "target": svc.Id, "path": "/api", "strip_path": true})
	deadline = time.Now().Add(5 * time.Second)
	for {
		res = request("/api/ping?x=1", host)
		body, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if strings.Contains(string(body), "path=/ping?x=1") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("live route update not applied: %s", body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	setCellState(t, app, cell, "stopped", "")
	deadline = time.Now().Add(5 * time.Second)
	for {
		res = request("/", host)
		body, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode == 503 && strings.Contains(string(body), "Temporarily unavailable") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("unavailable page not applied: %d %s", res.StatusCode, body)
		}
		time.Sleep(50 * time.Millisecond)
	}
	setCellState(t, app, cell, "running", "127.0.0.1")
	deadline = time.Now().Add(5 * time.Second)
	for {
		res = request("/", host)
		res.Body.Close()
		if res.StatusCode == 200 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("upstream did not recover")
		}
		time.Sleep(50 * time.Millisecond)
	}
	res = request("/.well-known/acme-challenge/test-acme-token", challengeHost)
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(body) != "test-acme-token.thumbprint" || res.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("gRPC ACME response: %d %s", res.StatusCode, body)
	}
	res = request("/.well-known/acme-challenge/wrong-token", challengeHost)
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Fatal("unknown challenge was served")
	}
	post, _ := http.NewRequest("POST", "http://"+httpAddr+"/.well-known/acme-challenge/test-acme-token", nil)
	post.Host = challengeHost
	res, err = client.Do(post)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 405 || res.Header.Get("Allow") != "GET" {
		t.Fatal("challenge method policy missing")
	}
	// Enable native service policy without redeploying the service.
	ipProfile, _ := app.FindFirstRecordByData("edge_configs", "kind", "crowdsec_ip")
	wafProfile, _ := app.FindFirstRecordByData("edge_configs", "kind", "appsec")
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("edge_configs", []string{ipProfile.Id, wafProfile.Id})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	waitStatus := func(path string, status int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			res := request(path, host)
			res.Body.Close()
			if res.StatusCode == status {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s status=%d expected=%d", path, res.StatusCode, status)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	waitStatus("/security-block", 403)
	assertForbiddenPage := func(address, method, path string, client *http.Client) {
		t.Helper()
		req, _ := http.NewRequest(method, address+path, nil)
		req.Host = host
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil || response.StatusCode != 403 || response.Header.Get("Content-Type") != "text/html; charset=utf-8" || response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("security forbidden response: status=%d headers=%v error=%v", response.StatusCode, response.Header, err)
		}
		if method == "HEAD" {
			if len(body) != 0 || response.ContentLength <= 0 {
				t.Fatal("forbidden HEAD response must advertise page length without a body")
			}
		} else if !strings.Contains(string(body), "<h1>This request was blocked.</h1>") || !strings.Contains(string(body), "<footer>angelbase</footer>") {
			t.Fatal("branded forbidden page missing")
		}
	}
	assertForbiddenPage("http://"+httpAddr, "GET", "/security-block", client)
	assertForbiddenPage("https://"+tlsAddr, "GET", "/security-block", tlsClient)
	assertForbiddenPage("https://"+tlsAddr, "HEAD", "/security-block", tlsClient)
	res = request("/security-upstream-forbidden", host)
	body, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 403 || string(body) != "application-forbidden" || res.Header.Get("Content-Type") != "text/plain" {
		t.Fatal("application forbidden response was replaced")
	}
	for _, tc := range []struct {
		name, address string
		client        *http.Client
	}{{"HTTP/1", "http://" + httpAddr, client}, {"HTTP/2", "https://" + tlsAddr, tlsClient}} {
		for _, payload := range []string{"exact=bytes&test=%00", strings.Repeat("x", 65536), "attack_canary"} {
			req, _ := http.NewRequest("POST", tc.address+"/security-echo", strings.NewReader(payload))
			req.Host = host
			req.Header.Set("X-Crowdsec-Appsec-Api-Key", "spoofed-security-canary")
			req.Header.Set("X-Crowdsec-Appsec-Ip", "6.6.6.6")
			if strings.HasPrefix(payload, "exact=") {
				req.Header.Set("Expect", "100-continue")
			}
			response, err := tc.client.Do(req)
			if err != nil {
				t.Fatal(tc.name, err)
			}
			body, _ := io.ReadAll(response.Body)
			response.Body.Close()
			if payload == "attack_canary" {
				if response.StatusCode != 403 {
					t.Fatal("body attack reached upstream")
				}
			} else if response.StatusCode != 200 || string(body) != payload {
				t.Fatalf("%s replay corrupted: status=%d bytes=%d expected=%d headers=%v", tc.name, response.StatusCode, len(body), len(payload), response.Header)
			}
		}
		req, _ := http.NewRequest("POST", tc.address+"/security-echo", strings.NewReader(strings.Repeat("x", 65537)))
		req.Host = host
		response, err := tc.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 413 {
			t.Fatal("oversize body accepted")
		}
	}
	if h3 := os.Getenv("KPROXY_H3_TEST_BINARY"); h3 != "" {
		ca := filepath.Join(t.TempDir(), "security-ca.pem")
		os.WriteFile(ca, []byte(chain), 0600)
		output, err := exec.Command(h3, tlsAddr, host, "/security-echo", ca, "--body", "exact=quic-body").CombinedOutput()
		if err != nil || string(output) != "exact=quic-body" {
			t.Fatalf("HTTP/3 security replay: %s %v", output, err)
		}
		output, err = exec.Command(h3, tlsAddr, host, "/security-block", ca).CombinedOutput()
		if err == nil || !strings.Contains(string(output), "403") {
			t.Fatalf("HTTP/3 AppSec ban: %s %v", output, err)
		}
	}
	streamed, _ := http.NewRequest("POST", "http://"+httpAddr+"/security-echo", io.NopCloser(strings.NewReader("chunked")))
	streamed.Host = host
	res, err = client.Do(streamed)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 413 {
		t.Fatal("unknown-length body bypassed reject policy")
	}
	// Fail open is explicit; strict profiles fail closed on AppSec errors.
	waitStatus("/security-error", 200)
	wafProfile.Set("config", map[string]any{"failure_action": "block", "oversize_action": "headers_only"})
	if err := app.Save(wafProfile); err != nil {
		t.Fatal(err)
	}
	waitStatus("/security-error", 503)
	large := strings.Repeat("y", 70000)
	reqLarge, _ := http.NewRequest("POST", "http://"+httpAddr+"/security-echo", strings.NewReader(large))
	reqLarge.Host = host
	res, err = client.Do(reqLarge)
	if err != nil {
		t.Fatal(err)
	}
	largeBody, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(largeBody) != large {
		t.Fatal("headers-only upload changed body")
	}
	for _, tc := range []struct {
		address string
		client  *http.Client
	}{{"http://" + httpAddr, client}, {"https://" + tlsAddr, tlsClient}} {
		streamed, _ := http.NewRequest("POST", tc.address+"/security-echo", io.NopCloser(strings.NewReader(large)))
		streamed.Host = host
		response, err := tc.client.Do(streamed)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != 200 || string(body) != large {
			t.Fatal("headers-only streaming upload changed body")
		}
	}
	ipBanned.Store(true)
	waitStatus("/", 403)
	assertForbiddenPage("http://"+httpAddr, "GET", "/", client)
	res = request("/.well-known/acme-challenge/test-acme-token", challengeHost)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("service IP ban blocked ACME")
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("edge_configs", []string{})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	waitStatus("/", 200)
	// A stopped backend must not interrupt a proxy with a valid in-memory snapshot.
	server.Stop()
	res = request("/", host)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("backend outage affected data plane")
	}
	res = request("/.well-known/acme-challenge/test-acme-token", challengeHost)
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Fatal("backend outage must fail challenge lookup")
	}
	time.Sleep(100 * time.Millisecond)
	raw, _ := os.ReadFile(log.Name())
	if strings.Contains(string(raw), "DO_NOT_LOG_THIS") || strings.Contains(string(raw), "RESPONSE_COOKIE_CANARY") || strings.Contains(string(raw), "bouncer-key-canary") || strings.Contains(string(raw), "spoofed-security-canary") || strings.Contains(string(raw), "attack_canary") {
		t.Fatal("cookie leaked into access log")
	}
	found, foundHTTP2 := false, false
	for _, line := range strings.Split(string(raw), "\n") {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["service_id"] == svc.Id {
			found = true
			if _, ok := record["logs_account_id"].(string); !ok {
				t.Fatal("tenant ID must be a string")
			}
			if request, ok := record["request"].(map[string]any); ok && request["proto"] == "HTTP/2.0" {
				if request["uri"] == "/h2-check?key=value" {
					foundHTTP2 = true
					if tlsRecord, _ := request["tls"].(map[string]any); tlsRecord["key_exchange_group"] != "X25519MLKEM768" {
						t.Fatalf("HTTP/2 log must record the key exchange group: %v", request["tls"])
					}
				} else if request["uri"] != "/cookies" && !strings.HasPrefix(fmt.Sprint(request["uri"]), "/security-") {
					t.Fatalf("HTTP/2 log must use path and query: %v", request["uri"])
				}
			}
		}
	}
	if !found {
		t.Fatalf("service access record missing: %s", raw)
	}
	if !foundHTTP2 {
		t.Fatal("HTTP/2 access record missing")
	}
}

func TestKproxyCertificateManagersRetireRemovedScopes(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	manager := newEdgeCertificateManager()
	defer manager.stop()
	cfg, err := manager.config(app, edge, svc.GetString("namespace"), false)
	if err != nil {
		t.Fatal(err)
	}
	manager.retain(map[*certmagic.Config]map[string]bool{cfg: {"old.example.com": true}})
	if len(manager.configs) != 1 {
		t.Fatal("active manager retired")
	}
	manager.retain(map[*certmagic.Config]map[string]bool{})
	if len(manager.configs) != 0 || len(manager.caches) != 0 || len(manager.issuers) != 0 {
		t.Fatal("obsolete manager retained")
	}
}

func TestKproxyACMEChallengeAuthority(t *testing.T) {
	app, svc, d := domainFixture(t)
	edge := kproxyEdge(t, app)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	// Only an active custom domain answers HTTP-01. Platform names use DNS-01 alone.
	d.Set("verification_method", "txt")
	d.Set("verified_at", types.NowDateTime())
	if err := app.Save(d); err != nil {
		t.Fatal(err)
	}
	host := d.GetString("hostname")
	platformHost := serviceHost(svc.GetString("name"), ns.GetString("slug"), "apps.example.com")
	active := true
	challengeType := "http-01"
	server := &edgeServer{p: &Platform{app: app}, challengeLookup: func(name string) (certmagic.Challenge, bool) {
		return certmagic.Challenge{Challenge: acme.Challenge{Type: challengeType, Token: "valid-token", KeyAuthorization: "valid-token.thumbprint"}}, active && name == host
	}}
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+strings.Repeat("test-token-", 4)))
	request := &edgev1.ACMEChallengeRequest{EdgeId: edge.Id, Hostname: host, Token: "valid-token"}
	if _, err := server.GetACMEChallenge(context.Background(), request); status.Code(err) != codes.Unauthenticated {
		t.Fatal("unauthenticated challenge lookup", err)
	}
	response, err := server.GetACMEChallenge(ctx, request)
	if err != nil || response.KeyAuthorization != "valid-token.thumbprint" {
		t.Fatal("active challenge", err)
	}
	for _, test := range []struct {
		host, token string
		code        codes.Code
	}{{host, "wrong-token", codes.NotFound}, {"unowned.example.com", "valid-token", codes.NotFound}, {platformHost, "valid-token", codes.NotFound}, {host, "../token", codes.InvalidArgument}, {host + ":80", "valid-token", codes.InvalidArgument}} {
		_, err := server.GetACMEChallenge(ctx, &edgev1.ACMEChallengeRequest{EdgeId: edge.Id, Hostname: test.host, Token: test.token})
		if status.Code(err) != test.code {
			t.Fatalf("challenge validation: %v", err)
		}
	}
	active = false
	if _, err = server.GetACMEChallenge(ctx, request); status.Code(err) != codes.NotFound {
		t.Fatal("expired challenge answered")
	}
	active = true
	challengeType = "dns-01"
	if _, err = server.GetACMEChallenge(ctx, request); status.Code(err) != codes.NotFound {
		t.Fatal("DNS challenge exposed through HTTP")
	}
	events, _ := app.CountRecords("activity_events")
	if events != 0 {
		t.Fatal("read-only challenge lookup emitted activity")
	}
}

func TestKproxyHasNoBackendUpstream(t *testing.T) {
	app, _, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	setConfig(t, app, "console.host", "console.example.com")
	setConfig(t, app, "storage.domain", "storage.example.com")
	collection, _ := app.FindCollectionByNameOrId("edges")
	if collection.Fields.GetByName("console_upstream") != nil {
		t.Fatal("legacy console_upstream field retained")
	}
	snapshot, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range snapshot.Routes {
		for _, host := range r.Hosts {
			if host == "console.example.com" || strings.Contains(host, "storage.example.com") {
				t.Fatal("backend proxy route retained")
			}
		}
	}
}

func TestKproxyProvisionImportsNamespaceCertificates(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	// The namespace's services wildcard, as CertMagic stored it on disk.
	host := "*." + ns.GetString("slug") + ".apps.example.com"
	safe := certmagic.StorageKeys.Safe(host)
	chain, key := testCertificate(t, []string{host}, time.Now().Add(90*24*time.Hour))
	source := t.TempDir()
	folder := filepath.Join(source, "certificates", "test", safe)
	if err := os.MkdirAll(folder, 0700); err != nil {
		t.Fatal(err)
	}
	for ext, value := range map[string]string{".crt": chain, ".key": key, ".json": "{}"} {
		if err := os.WriteFile(filepath.Join(folder, safe+ext), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	environment := filepath.Join(t.TempDir(), "env")
	count, err := ProvisionKproxy(app, edge.Id, source, environment, "http://127.0.0.1:7443")
	if err != nil || count != 1 {
		t.Fatal("provision", count, err)
	}
	stat, _ := os.Stat(environment)
	if stat.Mode().Perm() != 0600 {
		t.Fatal("credential file permissions")
	}
	content, _ := os.ReadFile(environment)
	if !strings.Contains(string(content), "KPROXY_TOKEN='") {
		t.Fatal("credential missing")
	}
	fresh, _ := app.FindRecordById("edges", edge.Id)
	if len(fresh.GetString("token_hash")) != 64 {
		t.Fatal("edge not provisioned")
	}
	material, err := loadManagedCertificate(context.Background(), app, certificateNeed{subject: host, scope: ns.Id})
	if err != nil || material == nil || material.PrivateKeyPem != key {
		t.Fatal("imported key unreadable", err)
	}
	if _, err = ProvisionKproxy(app, edge.Id, source, environment, "http://127.0.0.1:7443"); err == nil {
		t.Fatal("existing credential was replaced")
	}
}

func TestKproxyCertificateChallengeSelection(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	setConfig(t, app, storageDomainKey, "storage.example.com")
	edge.Set("dns_provider", "cloudflare")
	edge.Set("dns_token_env", "ANGELCLOUD_TEST_DNS_TOKEN")
	t.Setenv("ANGELCLOUD_TEST_DNS_TOKEN", "ignored-env-token")
	manager := newEdgeCertificateManager()
	defer manager.stop()
	scope := svc.GetString("namespace")
	custom, err := manager.config(app, edge, scope, false)
	if err != nil {
		t.Fatal("customer hostname must not require operator DNS credentials", err)
	}
	issuer := custom.Issuers[0].(*certmagic.ACMEIssuer)
	if issuer.DNS01Solver != nil || issuer.DisableHTTPChallenge || !issuer.DisableTLSALPNChallenge {
		t.Fatal("customer hostname must use HTTP-01")
	}
	if _, err := manager.config(app, edge, scope, true); err == nil {
		t.Fatal("wildcard issuance accepted missing DNS credentials")
	}
	token := mustCreate(t, app, "platform_config", map[string]any{"key": cloudflareAPITokenKey, "scope": "global", "value": "test-token"})
	wildcard, err := manager.config(app, edge, scope, true)
	if err != nil {
		t.Fatal(err)
	}
	issuer = wildcard.Issuers[0].(*certmagic.ACMEIssuer)
	if wildcard == custom || issuer.DNS01Solver == nil || !issuer.DisableHTTPChallenge {
		t.Fatal("wildcard must have a separate DNS-01 issuer in the same namespace")
	}
	solver := issuer.DNS01Solver.(*certmagic.DNS01Solver)
	if solver.DNSProvider.(*cloudflare.Provider).APIToken != "test-token" {
		t.Fatal("DNS provider did not load platform config")
	}
	token.Set("value", "rotated-token")
	if err := app.Save(token); err != nil {
		t.Fatal(err)
	}
	rotated, err := manager.config(app, edge, scope, true)
	if err != nil || rotated == wildcard {
		t.Fatal("token rotation reused the old issuer")
	}
	rotatedIssuer := rotated.Issuers[0].(*certmagic.ACMEIssuer)
	if rotatedIssuer.DNS01Solver.(*certmagic.DNS01Solver).DNSProvider.(*cloudflare.Provider).APIToken != "rotated-token" {
		t.Fatal("rotation did not update DNS credentials")
	}
	// Ordinary hostnames still share the HTTP issuer after DNS token rotation.
	reused, err := manager.config(app, edge, scope, false)
	if err != nil || reused != custom {
		t.Fatal("ordinary hostnames should share the HTTP issuer")
	}
	// Platform names never fall back to HTTP-01 on an edge without a DNS provider.
	edge.Set("dns_provider", "")
	if _, err := manager.config(app, edge, scope, true); !errors.Is(err, errNoDNSProvider) {
		t.Fatal("no DNS provider must refuse DNS-01 names, not fall back", err)
	}
}

// A saved runtime change doesn't move the header until its deploy: the routes keep the
// header of the runtime the current release runs.
func TestKproxyClientIPHeaderFollowsRelease(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	mustCreate(t, app, "service_routes", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "target": svc.Id, "path": "/api"})
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("client_ip_header", "CF-Connecting-IP")
	if err := app.Save(rt); err != nil {
		t.Fatal(err)
	}
	other := mustCreate(t, app, "runtimes", map[string]any{
		"name": "bun", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": rt.GetStringSlice("pools"), "enabled": true,
	})
	rel := mustCreate(t, app, "releases", map[string]any{
		"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 1, "status": "ready", "runtime": other.Id, "port": 3000,
	})
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("release", rel.Id)
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("runtime", other.Id)
	if err := app.Save(svc); err != nil {
		t.Fatalf("service didn't change runtime: %v", err)
	}

	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range snap.Routes {
		if r.Identity.GetServiceId() != svc.Id || r.ResponseStatus != 0 || r.RedirectHost != "" {
			continue
		}
		if r.ClientIpHeader != "" {
			t.Fatalf("route %q took the new runtime's client_ip_header %q", r.Path, r.ClientIpHeader)
		}
	}
}

// Routes to a service carry its runtime's client_ip_header, and changing it refreshes the edge.
func TestKproxyClientIPHeaderFollowsRuntime(t *testing.T) {
	app, svc, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	mustCreate(t, app, "service_routes", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "target": svc.Id, "path": "/api"})
	routes := func() map[string]string {
		t.Helper()
		snap, err := renderKproxySnapshot(app, edge)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]string{}
		for _, r := range snap.Routes {
			if r.Identity.GetServiceId() == svc.Id && r.ResponseStatus == 0 && r.RedirectHost == "" {
				out[r.Path] = r.ClientIpHeader
			}
		}
		if len(out) != 2 {
			t.Fatalf("expected the main and /api routes, got %v", out)
		}
		return out
	}
	for path, header := range routes() {
		if header != "" {
			t.Fatalf("route %q has client_ip_header %q without the runtime's", path, header)
		}
	}
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		t.Fatal(err)
	}
	rt.Set("client_ip_header", "CF-Connecting-IP")
	if !edgeRecordAffectsConfig(app, rt) || !edgeConfigChanged(rt) {
		t.Fatal("setting client_ip_header does not refresh the edge")
	}
	if err = app.Save(rt); err != nil {
		t.Fatal(err)
	}
	for path, header := range routes() {
		if header != "CF-Connecting-IP" {
			t.Fatalf("route %q has client_ip_header %q", path, header)
		}
	}
	rt, _ = app.FindRecordById("runtimes", rt.Id)
	rt.Set("description", "edited")
	if edgeRecordAffectsConfig(app, rt) && edgeConfigChanged(rt) {
		t.Fatal("an unrelated runtime edit refreshes the edge")
	}
	for _, bad := range []string{"Host", "content-length", "X-Angel-Service-Id", "bad header", "Forwarded", strings.Repeat("x", 65)} {
		rt, _ = app.FindRecordById("runtimes", rt.Id)
		rt.Set("client_ip_header", bad)
		if err := app.Save(rt); err == nil {
			t.Fatalf("client_ip_header %q was accepted", bad)
		}
	}
}
