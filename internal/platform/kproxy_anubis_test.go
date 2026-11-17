package platform

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	edgev1 "angelcloud/backend/api/edge/v1"
	"google.golang.org/grpc"
)

func TestAnubisServiceSettingSnapshotAndActivity(t *testing.T) {
	app, svc, d := domainFixture(t)
	profile, err := app.FindFirstRecordByData("edge_configs", "kind", "anubis")
	if err != nil {
		t.Fatal(err)
	}
	if profile.GetBool("default_enabled") || len(svc.GetStringSlice("edge_configs")) != 0 || svc.Collection().Fields.GetByName("anubis_enabled") != nil {
		t.Fatal("Anubis must be an opt-in profile, not a service field")
	}
	if err := saveDomainDNS(app, d.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	edge := kproxyEdge(t, app)
	edge.Set("traffic_capabilities", []string{"anubis"})
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	user, _ := app.FindRecordById("users", ns.GetStringSlice("writers")[0])
	token, _ := user.NewAuthToken()
	catalog := activityCall(t, app, token, "GET", "/api/services/"+svc.Id+"/traffic-configs", "", 200)
	if !strings.Contains(string(catalog), `"kind":"anubis"`) || strings.Contains(string(catalog), `"config":`) {
		t.Fatal("Anubis missing from safe profile catalog")
	}
	activityCall(t, app, token, "PATCH", "/api/collections/services/records/"+svc.Id, `{"edge_configs":["`+profile.Id+`"]}`, 200)
	snap, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	hosts := map[string]bool{}
	for _, r := range snap.Routes {
		if r.Identity == nil || r.Identity.ServiceId != svc.Id {
			continue
		}
		if r.ResponseStatus != 0 {
			if r.AnubisEnabled {
				t.Fatal("platform probe protected")
			}
			continue
		}
		if !r.AnubisEnabled {
			t.Fatal("hostname missing protection")
		}
		for _, h := range r.Hosts {
			hosts[h] = true
		}
	}
	if !hosts[d.GetString("hostname")] || len(hosts) < 2 {
		t.Fatalf("missing hosts: %v", hosts)
	}
	if checkTrafficCapabilities(snap, nil) == nil {
		t.Fatal("old edge accepted Anubis policy")
	}
	if err := checkTrafficCapabilities(snap, []string{"anubis"}); err != nil {
		t.Fatal(err)
	}
	events, _ := app.FindAllRecords("activity_events")
	if len(events) != 1 {
		t.Fatalf("activity count %d", len(events))
	}
	data, _ := json.Marshal(events[0].Get("details"))
	if !strings.Contains(string(data), "edge_configs") {
		t.Fatalf("setting missing from activity: %s", data)
	}
}

func TestKproxyAnubisEndToEnd(t *testing.T) {
	binary := os.Getenv("KPROXY_TEST_BINARY")
	if binary == "" {
		t.Skip("set KPROXY_TEST_BINARY to built kproxy")
	}
	app, svc, d := domainFixture(t)
	edge := kproxyEdge(t, app)
	var appRequests, checks, challengeRequests atomic.Int32
	var mode atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		appRequests.Add(1)
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %s %s", r.Method, r.URL.RequestURI(), body)
	}))
	defer upstream.Close()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(upstream.URL, "http://"))
	runner := firstRecordID(t, app, "runners")
	rel := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready", "runner": runner, "port": port})
	cell := mustCreate(t, app, "cells", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "slot": 2, "desired_state": "running", "runner": runner, "release": rel.Id, "tier": svc.GetString("tier")})
	setCellState(t, app, cell, "running", "127.0.0.1")
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	host := serviceHost(svc.GetString("name"), ns.GetString("slug"), "apps.example.com")
	if err := saveDomainDNS(app, d.Id, domainTarget(app, svc), domainTarget(app, svc), nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	anubis := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != host && r.Host != d.GetString("hostname") {
			t.Errorf("lost customer hostname: %s", r.Host)
		}
		if r.Header.Get("X-Real-IP") != "127.0.0.1" || r.Header.Get("X-Original-URI") != "" {
			t.Error("untrusted metadata reached Anubis")
		}
		if r.URL.Path == "/.within.website/x/cmd/anubis/api/check" {
			checks.Add(1)
			body, _ := io.ReadAll(r.Body)
			if r.Method != "GET" || len(body) != 0 || r.ContentLength > 0 {
				t.Error("check must be bodyless GET")
			}
			if r.Header.Get("X-Forwarded-Host") != r.Host || r.Header.Get("X-Forwarded-Proto") != "http" || r.Header.Get("X-Forwarded-Uri") == "" || r.Header.Get("X-Forwarded-Method") == "" || r.Header.Get("X-Forwarded-Method") == "SPOOF" || r.UserAgent() != "anubis-test" {
				t.Error("missing check metadata")
			}
			switch mode.Load() {
			case 1:
				w.WriteHeader(403)
				return
			case 2:
				w.WriteHeader(302)
				return
			case 3:
				time.Sleep(3200 * time.Millisecond)
				w.WriteHeader(204)
				return
			}
			if c, err := r.Cookie("pass"); err == nil && c.Value == "valid" {
				w.WriteHeader(204)
			} else {
				w.WriteHeader(401)
			}
			return
		}
		challengeRequests.Add(1)
		if r.Method != "GET" {
			t.Error("challenge must start as GET")
		}
		http.SetCookie(w, &http.Cookie{Name: "pass", Value: "valid", Path: "/", HttpOnly: true})
		http.SetCookie(w, &http.Cookie{Name: "second", Value: "kept", Path: "/"})
		w.Header().Set("Location", r.URL.Query().Get("redir"))
		w.WriteHeader(303)
	}))
	defer anubis.Close()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	edgev1.RegisterEdgeServer(server, &edgeServer{p: &Platform{app: app}})
	go server.Serve(listener)
	defer server.Stop()
	httpAddr, tlsAddr, adminAddr := freeAddress(t), freeAddress(t), freeAddress(t)
	log, err := os.Create(filepath.Join(t.TempDir(), "proxy.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	cmd := exec.Command(binary, "--backend", "http://"+listener.Addr().String(), "--edge-id", edge.Id, "--http", httpAddr, "--https", tlsAddr, "--quic", tlsAddr, "--bridge", freeAddress(t), "--admin", adminAddr, "--anubis-address", strings.TrimPrefix(anubis.URL, "http://"))
	cmd.Env = append(os.Environ(), "KPROXY_TOKEN="+strings.Repeat("test-token-", 4))
	cmd.Stdout = log
	cmd.Stderr = log
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			cmd.Process.Kill()
			<-done
		}
	}()
	client := &http.Client{Timeout: 6 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, path, hostname, cookie, body string) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(context.Background(), method, "http://"+httpAddr+path, strings.NewReader(body))
		req.Host = hostname
		req.Header.Set("Cookie", cookie)
		req.Header.Set("User-Agent", "anubis-test")
		req.Header.Set("X-Real-IP", "6.6.6.6")
		req.Header.Set("X-Original-URI", "/spoofed")
		req.Header.Set("X-Forwarded-Method", "SPOOF")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	// Wait for the initial snapshot without hitting either Anubis or the app.
	deadline := time.Now().Add(15 * time.Second)
	for {
		res, err := client.Get("http://" + adminAddr + "/readyz")
		if err == nil {
			b, _ := io.ReadAll(res.Body)
			res.Body.Close()
			if res.StatusCode == 200 && bytes.Contains(b, []byte(`"revision":"`)) {
				break
			}
		}
		if time.Now().After(deadline) {
			b, _ := os.ReadFile(log.Name())
			t.Fatalf("not ready: %s", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	res := request("POST", "/disabled?a=1&b=2", host, "", "disabled-body")
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), "disabled-body") || checks.Load() != 0 {
		t.Fatal("disabled service checked")
	}
	res = request("GET", "/.within.website/asset.js", host, "", "")
	res.Body.Close()
	if res.StatusCode != 200 || challengeRequests.Load() != 0 {
		t.Fatal("disabled service intercepted challenge namespace")
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	profile, err := app.FindFirstRecordByData("edge_configs", "kind", "anubis")
	if err != nil {
		t.Fatal(err)
	}
	svc.Set("edge_configs", []string{profile.Id})
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for {
		res = request("GET", "/", host, "", "")
		res.Body.Close()
		if res.StatusCode == 303 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("policy not applied")
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, hostname := range []string{host, d.GetString("hostname")} {
		original := "/search?one=1&two=two%20words&next=%2Ffoo%3Fa%3D1%26b%3D2"
		before := appRequests.Load()
		res = request("POST", original, hostname, "", "must-not-reach-app")
		res.Body.Close()
		if res.StatusCode != 303 || res.Header.Get("Cache-Control") != "no-store" || appRequests.Load() != before {
			t.Fatal("unauthenticated request passed")
		}
		location := res.Header.Get("Location")
		u, err := url.Parse(location)
		if err != nil || len(u.Query()) != 1 || u.Query().Get("redir") != original || u.Host != "" {
			t.Fatalf("bad challenge redirect %s", location)
		}
		count := checks.Load()
		res = request("GET", location, hostname, "", "")
		res.Body.Close()
		if res.StatusCode != 303 || checks.Load() != count || len(res.Header.Values("Set-Cookie")) != 2 || res.Header.Get("Location") != original {
			t.Fatal("challenge proxy lost cookies or query")
		}
		res = request("GET", res.Header.Get("Location"), hostname, "pass=valid", "")
		b, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || !strings.Contains(string(b), original) {
			t.Fatalf("round trip failed: %s", b)
		}
		payload := "exact=allowed&body=unchanged"
		res = request("POST", original, hostname, "pass=valid", payload)
		b, _ = io.ReadAll(res.Body)
		res.Body.Close()
		if res.StatusCode != 200 || string(b) != "POST "+original+" "+payload {
			t.Fatalf("POST changed: %s", b)
		}
	}
	count := checks.Load()
	res = request("GET", domainProbePath, d.GetString("hostname"), "", "")
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(b) != d.Id || checks.Load() != count {
		t.Fatal("domain verification challenged")
	}
	for _, tc := range []struct {
		mode   int32
		status int
	}{{1, 403}, {2, 502}, {3, 504}} {
		mode.Store(tc.mode)
		before := appRequests.Load()
		res = request("GET", "/", host, "pass=valid", "")
		res.Body.Close()
		if res.StatusCode != tc.status || appRequests.Load() != before {
			t.Fatalf("mode %d status %d", tc.mode, res.StatusCode)
		}
	}
	anubis.Close()
	before := appRequests.Load()
	res = request("GET", "/", host, "pass=valid", "")
	res.Body.Close()
	if res.StatusCode != 502 || appRequests.Load() != before {
		t.Fatal("Anubis downtime allowed application traffic")
	}
	if challengeRequests.Load() != 2 {
		t.Fatal("unexpected challenge request count")
	}
}
