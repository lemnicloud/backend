package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestStoppedServiceRunsNothingAndKeepsLimits(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	setDefaultLimits(t, app, map[string]any{limitCPUKey: 1, limitMemoryKey: 1024})
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	path := "/api/collections/services/records/" + svc.Id
	if res := jsonRequest(t, srv.URL, "PATCH", path, token, `{"desired_state":"stopped","cell_count":50}`); res.status != 200 {
		t.Fatalf("stop and scale: %d %s", res.status, res.body)
	}
	running := func() int {
		cells, err := app.FindAllRecords("cells", dbx.HashExp{"service": svc.Id, "desired_state": "running"})
		if err != nil {
			t.Fatal(err)
		}
		return len(cells)
	}
	if n := running(); n != 0 {
		t.Fatalf("a stopped service wants %d cells", n)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, token, `{"desired_state":"running"}`); res.status != 400 {
		t.Fatalf("starting past the limit: %d %s", res.status, res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, token, `{"desired_state":"","cell_count":50}`); res.status != 400 {
		t.Fatalf("empty desired_state past the limit: %d %s", res.status, res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, token, `{"desired_state":"running","cell_count":2}`); res.status != 200 {
		t.Fatalf("starting within the limit: %d %s", res.status, res.body)
	}
	if n := running(); n != 2 {
		t.Fatalf("running %d cells, want 2", n)
	}
}

func TestEnvSizeLimits(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	srv := serveApp(t, app)
	token := userToken(t, app, "erin")
	put := func(vars []map[string]any) fileHTTPResult {
		body, _ := json.Marshal(map[string]any{"vars": vars})
		return jsonRequest(t, srv.URL, "PUT", "/api/services/"+svc.Id+"/env", token, string(body))
	}
	big := strings.Repeat("x", 60000)
	var tooMuch []map[string]any
	for _, k := range []string{"A", "B", "C", "D", "E"} {
		tooMuch = append(tooMuch, map[string]any{"key": k, "value": big})
	}
	if res := put(tooMuch); res.status != 400 {
		t.Fatalf("300 KB of variables: %d %s", res.status, res.body)
	}
	if res := put([]map[string]any{{"key": "LD_PRELOAD", "value": "/srv/x.so"}}); res.status != 400 {
		t.Fatalf("LD_PRELOAD: %d %s", res.status, res.body)
	}
	if res := put(tooMuch[:3]); res.status != 200 {
		t.Fatalf("180 KB of variables: %d %s", res.status, res.body)
	}
	// 180 KB on 100 cells is 18 MB of snapshot.
	res := jsonRequest(t, srv.URL, "PATCH", "/api/collections/services/records/"+svc.Id, token, `{"cell_count":100}`)
	if res.status != 400 || !strings.Contains(string(res.body), "too large") {
		t.Fatalf("scaling past the namespace's load: %d %s", res.status, res.body)
	}
}

func TestOversizedSnapshotKeepsSession(t *testing.T) {
	huge := &runnerv1.Snapshot{Revision: 7, Config: map[string][]byte{"k": []byte(strings.Repeat("x", snapshotPartSize*(snapshotPartMax+1)))}}
	err := writeSnapshot(func(*runnerv1.BackendToRunner) error { return errors.New("nothing should be sent") }, huge)
	if status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("err = %v", err)
	}
	app := newApp(t)
	s := newRunnerServer(&Platform{app: app})
	if err := s.sendSnapshot(refusingStream{}, "r1", huge); err != nil {
		t.Fatalf("an oversized snapshot ended the session: %v", err)
	}
}

type refusingStream struct{ runnerv1.Runner_ConnectServer }

func (refusingStream) Send(*runnerv1.BackendToRunner) error {
	return errors.New("nothing should be sent")
}

func TestPublicRepoHost(t *testing.T) {
	for url, want := range map[string]bool{
		"https://github.com/a/b.git":      true,
		"https://git.example.com/a/b":     true,
		"https://host1.example.c0m/a":     true,
		"https://127.0.0.1/a/b":           false,
		"https://169.254.169.254/a/b":     false,
		"https://[::1]/a/b":               false,
		"https://localhost/a/b":           false,
		"https://api.localhost/a/b":       false,
		"https://2130706433/a/b":          false,
		"https://0x7f000001/a/b":          false,
		"https://127.1/a/b":               false,
		"https://user:tok@github.com/a/b": false, // credentials belong in a Git secret
		"git@127.0.0.1:a/b":               false,
		"ssh://git@[::1]/a/b":             false,
		"git@localhost:a/b":               false,
	} {
		if got := validRepoURL(url); got != want {
			t.Errorf("validRepoURL(%q) = %v", url, got)
		}
	}
}

func TestOversizedActiveEdgeConfigIsReplaced(t *testing.T) {
	loaded := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, `{"x":"`+strings.Repeat("y", 17<<20)+`"}`)
			return
		}
		loaded = true
	}))
	defer srv.Close()
	changed, err := syncCaddyConfig(t.Context(), srv.URL, []byte(`{}`))
	if err != nil || !changed || !loaded {
		t.Fatalf("changed=%v loaded=%v err=%v", changed, loaded, err)
	}
}

func TestChargeKeepsTopUpMadeDuringQueries(t *testing.T) {
	app := newApp(t)
	svc, _, _ := deployFixture(t, app, 1)
	minute := time.Now().UTC().Truncate(time.Minute)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("credits", 100)
	ns.Set("credits_minute", 0)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	// The metrics query is when a top-up can slip in.
	vm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fresh, _ := app.FindRecordById("namespaces", ns.Id)
		if fresh.GetFloat("credits") == 100 {
			fresh.Set("credits", 1000)
			if err := app.Save(fresh); err != nil {
				t.Error(err)
			}
		}
		_, _ = io.WriteString(w, `{"status":"success","data":{"result":[]}}`)
	}))
	defer vm.Close()
	setConfig(t, app, "monitoring.datasource_url", vm.URL)
	at := minute.Add(-time.Duration(minute.Minute()) * time.Minute)
	if err := billDueNamespaces(app, at); err != nil {
		t.Fatal(err)
	}
	fresh, _ := app.FindRecordById("namespaces", ns.Id)
	if got := fresh.GetFloat("credits"); got != 1000 {
		t.Fatalf("credits = %v, want the top-up kept", got)
	}
}

func TestEdgeRedirectsPlainHTTPWithTrustedCertificate(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, "services.domain", "apps.test")
	setConfig(t, app, "console.host", "console.test")
	edge := mustCreate(t, app, "edges", map[string]any{"name": "e1", "admin_url": "http://127.0.0.1:2019", "console_upstream": "127.0.0.1:3000", "tls_certificate": "/c.pem", "tls_key": "/k.pem"})
	raw, err := renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"Strict-Transport-Security"`, `https://{http.request.host}{http.request.uri}`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("config lacks %s", want)
		}
	}

	// Without a certificate browsers trust, plain HTTP keeps serving.
	edge.Set("tls_certificate", "")
	edge.Set("tls_key", "")
	if err := app.Save(edge); err != nil {
		t.Fatal(err)
	}
	raw, err = renderCaddyConfig(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "Strict-Transport-Security") || strings.Contains(string(raw), "{http.request.uri}\"]") {
		t.Error("redirected without a trusted certificate")
	}
}

func TestCertificateNamesStayOffPlatformHosts(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, "services.domain", "apps.example.com")
	setConfig(t, app, "console.host", "console.example.com")
	setConfig(t, app, storageDomainKey, "s3.example.com")
	setConfig(t, app, "monitoring.public_url", "https://grafana.example.com/")
	d := mustFakeDomain(t, app)
	for name, conflict := range map[string]bool{
		"app.customer.com":      false,
		"*.customer.com":        false,
		"*.s3.example.com":      true,
		"a.s3.example.com":      true,
		"s3.example.com":        true,
		"*.acme.s3.example.com": true,
		"grafana.example.com":   true,
		"*.example.com":         true,
		"*.apps.example.com":    true,
		"console.example.com":   true,
	} {
		if got := domainCertificateConflict(app, d, []string{name}) != ""; got != conflict {
			t.Errorf("%s: conflict = %v, want %v", name, got, conflict)
		}
	}
	for host, allowed := range map[string]bool{"app.customer.com": true, "x.s3.example.com": false, "grafana.example.com": false} {
		if got := customHostnameAllowed(app, host); got != allowed {
			t.Errorf("%s: allowed = %v", host, got)
		}
	}
}

func mustFakeDomain(t *testing.T, app *tests.TestApp) *core.Record {
	t.Helper()
	svc, _, _ := deployFixture(t, app, 1)
	return mustCreate(t, app, "domains", map[string]any{"namespace": svc.GetString("namespace"), "service": svc.Id, "hostname": "app.customer.com", "status": "pending"})
}

func TestSoleOwnerCantDeleteAccount(t *testing.T) {
	app := newApp(t)
	u, err := newUser(t, app, "solo")
	if err != nil {
		t.Fatal(err)
	}
	ns := mustCreate(t, app, "namespaces", map[string]any{"slug": "solo-team", "kind": "shared"})
	if err := addMember(app, ns.Id, u.Id, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(u); err == nil || !strings.Contains(err.Error(), "only owner") {
		t.Fatalf("delete: %v", err)
	}
	other, _ := newUser(t, app, "other")
	if err := addMember(app, ns.Id, other.Id, "owner"); err != nil {
		t.Fatal(err)
	}
	if err := app.Delete(u); err != nil {
		t.Fatalf("delete with another owner: %v", err)
	}
}

func TestHandleCantChange(t *testing.T) {
	app := newApp(t)
	u, err := newUser(t, app, "bob")
	if err != nil {
		t.Fatal(err)
	}
	u, _ = app.FindRecordById("users", u.Id)
	u.Set("handle", "robert")
	if err := app.Save(u); err == nil {
		t.Fatal("handle changed")
	}
}

func TestStorageDomainFollowsConfig(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	if p.storageHost("a.s3.test") {
		t.Fatal("no domain is set")
	}
	setConfig(t, app, storageDomainKey, "s3.test")
	if !p.storageHost("a.s3.test:443") {
		t.Fatal("new domain not seen")
	}
	setConfig(t, app, storageDomainKey, "other.test")
	if p.storageHost("a.s3.test") || !p.storageHost("a.other.test") {
		t.Fatal("changed domain not seen")
	}
	rec, _ := app.FindFirstRecordByData("platform_config", "key", storageDomainKey)
	if err := app.Delete(rec); err != nil {
		t.Fatal(err)
	}
	if p.storageHost("a.other.test") {
		t.Fatal("deleted domain still seen")
	}
}

func TestPruneReleases(t *testing.T) {
	app := newApp(t)
	svc, first, runner := deployFixture(t, app, 0)
	first.Set("source_code", "old")
	first.Set("dataset", "gone")
	if err := app.Save(first); err != nil {
		t.Fatal(err)
	}
	newest := first
	for i := 2; i <= keepReleases+5; i++ {
		newest = mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": i, "status": "ready", "runner": runner.Id, "dataset": "gone", "source_code": "code"})
		mustCreate(t, app, "deployments", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "release": newest.Id, "kind": "deploy", "status": "succeeded"})
	}
	if err := setRelease(app, svc.Id, newest); err != nil {
		t.Fatal(err)
	}
	if err := pruneReleases(app, svc.Id); err != nil {
		t.Fatal(err)
	}
	left, _ := app.CountRecords("releases", dbx.HashExp{"service": svc.Id})
	deployments, _ := app.CountRecords("deployments", dbx.HashExp{"service": svc.Id})
	if left != keepReleases || deployments != keepReleases {
		t.Errorf("releases=%d deployments=%d", left, deployments)
	}
	if _, err := app.FindRecordById("releases", first.Id); err == nil {
		t.Error("the oldest release is still there")
	}
	rels, _ := app.FindAllRecords("releases", dbx.HashExp{"service": svc.Id})
	for _, r := range rels {
		if has := plainField(t, app, "releases", r.Id, "source_code") != ""; has != (r.Id == newest.Id) {
			t.Errorf("release %d source kept = %v", r.GetInt("version"), has)
		}
	}
}

func TestEnvReleaseSharesTreeSource(t *testing.T) {
	app := newApp(t)
	svc, rel, _ := deployFixture(t, app, 0)
	svc, _ = app.FindRecordById("services", svc.Id)
	svc.Set("repo_url", "")
	svc.Set("source_filename", "main.js")
	svc.Set("source_code", "console.log(1)")
	if err := app.Save(svc); err != nil {
		t.Fatal(err)
	}
	rel.Set("source_filename", "main.js")
	rel.Set("source_code", "console.log(1)")
	rel.Set("tree", rel.Id)
	if err := app.Save(rel); err != nil {
		t.Fatal(err)
	}
	if err := setRelease(app, svc.Id, rel); err != nil {
		t.Fatal(err)
	}
	if _, err := envRelease(app, svc.Id, "", []string{"set A"}); err != nil {
		t.Fatal(err)
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	current, _ := app.FindRecordById("releases", svc.GetString("release"))
	if current.Id == rel.Id || plainField(t, app, "releases", current.Id, "source_code") != "" {
		t.Fatalf("env release copied the source")
	}
	srv := serveApp(t, app)
	res := jsonRequest(t, srv.URL, "GET", "/api/services/"+svc.Id+"/deployed-source", userToken(t, app, "erin"), "")
	if res.status != 200 || !strings.Contains(string(res.body), "console.log(1)") {
		t.Fatalf("deployed-source: %d %s", res.status, res.body)
	}
}

func TestContentHashAndCopySource(t *testing.T) {
	body := "hello"
	sum := "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	read := func(hash string) error {
		h := http.Header{}
		h.Set("X-Amz-Content-Sha256", hash)
		_, err := io.ReadAll(decodeS3Body(strings.NewReader(body), h))
		return err
	}
	if err := read(sum); err != nil {
		t.Errorf("right hash: %v", err)
	}
	if err := read("UNSIGNED-PAYLOAD"); err != nil {
		t.Errorf("unsigned: %v", err)
	}
	if err := read(strings.Repeat("0", 64)); !errors.Is(err, errContentHash) {
		t.Errorf("wrong hash: %v", err)
	}
	if b, k := parseCopySource("/files/dir%20a/%C3%A9.txt?versionId=1"); b != "files" || k != "dir a/é.txt" {
		t.Errorf("copy source = %q %q", b, k)
	}
}

func TestS3UploadsSkipBodyLimit(t *testing.T) {
	app := newApp(t)
	setConfig(t, app, storageDomainKey, "s3.test")
	srv := serveApp(t, app)
	req, _ := http.NewRequest("PUT", srv.URL+"/bucket/key", bytes.NewReader(make([]byte, 40<<20)))
	req.Host = "acme.s3.test"
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusRequestEntityTooLarge {
		t.Fatal("a 40 MiB S3 PUT hit the body limit")
	}
}

func TestSnapshotCarriesVolumeS3Settings(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 0)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	vol := readyVolume(t, app, svc.GetString("namespace"), tierPool(app, tier), "files", true, true)
	before := revision(t, app)
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	body, err := snapshotProto(snap)
	if err != nil {
		t.Fatal(err)
	}
	var found *runnerv1.Volume
	for _, v := range body.GetVolumes() {
		if v.GetId() == vol.Id {
			found = v
		}
	}
	if found == nil || !found.GetS3() || !found.GetPublic() {
		t.Fatalf("volume in snapshot = %v", found)
	}
	vol, _ = app.FindRecordById("volumes", vol.Id)
	vol.Set("public", false)
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	if revision(t, app) == before {
		t.Error("changing a volume's S3 setting didn't reach runners")
	}
}

func TestOnlyOperatorsShrinkVolumes(t *testing.T) {
	app := newApp(t)
	svc, _, runner := deployFixture(t, app, 0)
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	vol := readyVolume(t, app, svc.GetString("namespace"), tierPool(app, tier), "files", false, false)
	vol, _ = app.FindRecordById("volumes", vol.Id)
	vol.Set("size_mb", 1024)
	vol.Set("status", "ready")
	vol.Set("used_bytes", 50<<20)
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	srv := serveApp(t, app)
	path := "/api/collections/volumes/records/" + vol.Id
	operator := superuserToken(t, app)
	size := func() int {
		r, _ := app.FindRecordById("volumes", vol.Id)
		return r.GetInt("size_mb")
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, userToken(t, app, "erin"), `{"size_mb":512}`); res.status != 403 || size() != 1024 {
		t.Fatalf("user shrink: %d, size %d, %s", res.status, size(), res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, userToken(t, app, "erin"), `{"size_mb":2048}`); res.status != 200 || size() != 2048 {
		t.Fatalf("user grow: %d, size %d, %s", res.status, size(), res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, operator, `{"size_mb":60}`); res.status != 400 || size() != 2048 {
		t.Fatalf("operator below the floor: %d, size %d, %s", res.status, size(), res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, operator, `{"size_mb":66}`); res.status != 200 || size() != 66 {
		t.Fatalf("operator shrink: %d, size %d, %s", res.status, size(), res.body)
	}
	vol, _ = app.FindRecordById("volumes", vol.Id)
	vol.Set("status", "pending")
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, operator, `{"size_mb":200}`); res.status != 200 {
		t.Fatalf("operator grow while pending: %d %s", res.status, res.body)
	}
	if res := jsonRequest(t, srv.URL, "PATCH", path, operator, `{"size_mb":100}`); res.status != 400 {
		t.Fatalf("operator shrink while not ready: %d %s", res.status, res.body)
	}
}
