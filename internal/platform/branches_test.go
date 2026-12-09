package platform

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

type branchFixture struct {
	app    *tests.TestApp
	p      *Platform
	parent *core.Record
	runner *core.Record
	volume *core.Record
	base   string
	token  string
}

func newBranchFixture(t *testing.T) branchFixture {
	t.Helper()
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := Register(app)
	svc, _, runner := deployFixture(t, app, 1)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	ns.Set("credits", 1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	runner.Set("last_heartbeat", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	if err := seedEnv(app, svc, []envVarInput{
		{Key: "DATABASE_URL", Value: ptr("postgres://prod"), Secret: true, Stage: envStageRun},
		{Key: "MODE", Value: ptr("production"), Stage: envStageRun},
		{Key: "BUILD_TOKEN", Value: ptr("tok"), Secret: true, Stage: envStageBuild},
		{Key: "LOCKED", Value: ptr("fixed"), Stage: envStageRun},
	}, map[string]bool{"LOCKED": true}); err != nil {
		t.Fatal(err)
	}
	tier, _ := app.FindRecordById("tiers", svc.GetString("tier"))
	vol := mustCreate(t, app, "volumes", map[string]any{"namespace": svc.GetString("namespace"), "pool": tierPool(app, tier), "name": "uploads",
		"size_mb": 1024, "service": svc.Id, "mount_path": "uploads"})
	vol, _ = app.FindRecordById("volumes", vol.Id)
	vol.Set("status", "ready")
	vol.Set("used_bytes", 100<<20)
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	// The runtime is built for the pool, so a new branch deploys.
	if v, err := app.FindFirstRecordByData("runtime_versions", "runtime", svc.GetString("runtime")); err == nil {
		v.Set("status", "ready")
		v.Set("pool", tierPool(app, tier))
		if err := app.Save(v); err != nil {
			t.Fatal(err)
		}
	}
	svc, _ = app.FindRecordById("services", svc.Id)
	srv := serveApp(t, app)
	return branchFixture{app: app, p: p, parent: svc, runner: runner, volume: vol, base: srv.URL, token: userToken(t, app, "erin")}
}

func ptr(s string) *string { return &s }

func (f branchFixture) create(t *testing.T, body string) fileHTTPResult {
	t.Helper()
	return jsonRequest(t, f.base, "POST", "/api/services/"+f.parent.Id+"/branches", f.token, body)
}

func (f branchFixture) env(t *testing.T, svc *core.Record) map[string]*core.Record {
	t.Helper()
	rows, values, err := envValues(f.app, svc)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*core.Record{}
	for _, r := range rows {
		r.Set("plain", values[r.GetString("key")])
		out[r.GetString("key")] = r
	}
	return out
}

func branchFromResult(t *testing.T, app core.App, res fileHTTPResult) *core.Record {
	t.Helper()
	if res.status != 200 {
		t.Fatalf("create branch: %d %s", res.status, res.body)
	}
	var out struct {
		Service struct {
			ID string `json:"id"`
		} `json:"service"`
	}
	if err := json.Unmarshal(res.body, &out); err != nil || out.Service.ID == "" {
		t.Fatalf("create branch: %v %s", err, res.body)
	}
	b, err := app.FindRecordById("services", out.Service.ID)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestBranchCopiesCompiled(t *testing.T) {
	f := newBranchFixture(t)
	rt, _ := f.app.FindRecordById("runtimes", f.parent.GetString("runtime"))
	rt.Set("compiled_default", true)
	if err := f.app.Save(rt); err != nil {
		t.Fatal(err)
	}
	f.parent.Set("compiled", true)
	f.parent.Set("target_binary", "bin/server")
	if err := f.app.Save(f.parent); err != nil {
		t.Fatal(err)
	}
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	if !b.GetBool("compiled") || b.GetString("target_binary") != "bin/server" {
		t.Fatalf("branch compiled = %v %q", b.GetBool("compiled"), b.GetString("target_binary"))
	}
}

func TestCreateBranch(t *testing.T) {
	f := newBranchFixture(t)

	// Variables edited: a new secret value, one kept, one added. The build variable is left out.
	res := f.create(t, `{"name":"hello-staging","ref":"staging",
		"env":[{"key":"DATABASE_URL","secret":true,"value":"postgres://staging"},{"key":"MODE"},{"key":"LOCKED"},{"key":"NEW","value":"yes"}],
		"volumes":{"`+f.volume.Id+`":{"data":"empty","size_mb":256}}}`)
	b := branchFromResult(t, f.app, res)
	if b.GetString("parent") != f.parent.Id || b.GetString("ref") != "staging" || b.GetInt("cell_count") != 1 ||
		b.GetString("tier") != f.parent.GetString("tier") || b.GetString("runtime") != f.parent.GetString("runtime") ||
		b.GetString("entrypoint") != f.parent.GetString("entrypoint") || b.GetString("network") != "" {
		t.Fatalf("branch = %+v", b.FieldsData())
	}
	if got := plainField(t, f.app, "services", b.Id, "repo_url"); got != "https://git.example.com/hello.git" {
		t.Fatalf("repo_url = %q", got)
	}
	env := f.env(t, b)
	if len(env) != 4 || env["DATABASE_URL"].GetString("plain") != "postgres://staging" || !env["DATABASE_URL"].GetBool("secret") ||
		env["MODE"].GetString("plain") != "production" || env["NEW"].GetString("plain") != "yes" ||
		!env["LOCKED"].GetBool("immutable") || env["BUILD_TOKEN"] != nil {
		t.Fatalf("branch env = %v", env)
	}
	if parentEnv := f.env(t, f.parent); parentEnv["DATABASE_URL"].GetString("plain") != "postgres://prod" {
		t.Fatal("the parent's variables changed")
	}
	vols, _ := f.app.FindAllRecords("volumes", dbx.HashExp{"service": b.Id})
	if len(vols) != 1 || vols[0].GetString("name") != "uploads-staging" || vols[0].GetInt("size_mb") != 256 ||
		vols[0].GetString("runner") != f.volume.GetString("runner") || vols[0].GetString("mount_path") != "uploads" ||
		vols[0].GetString("copy_from") != "" || vols[0].GetBool("s3") {
		t.Fatalf("branch volumes = %+v", vols)
	}

	// Without env, every variable comes along, build and secret ones too.
	res = f.create(t, `{"name":"hello-qa","ref":"qa"}`)
	qa := branchFromResult(t, f.app, res)
	env = f.env(t, qa)
	if len(env) != 4 || env["BUILD_TOKEN"].GetString("plain") != "tok" || env["BUILD_TOKEN"].GetString("stage") != envStageBuild ||
		env["DATABASE_URL"].GetString("plain") != "postgres://prod" {
		t.Fatalf("copied env = %v", env)
	}
	vols, _ = f.app.FindAllRecords("volumes", dbx.HashExp{"service": qa.Id})
	if len(vols) != 1 || vols[0].GetString("name") != "uploads-qa" || vols[0].GetInt("size_mb") != 1024 {
		t.Fatalf("default volume = %+v", vols)
	}

	parentTier, err := f.app.FindRecordById("tiers", f.parent.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	pool := tierPool(f.app, parentTier)
	bigger := mustCreate(t, f.app, "tiers", map[string]any{"name": "ax2", "pool": pool, "cpu": 1, "memory_mb": 1024, "enabled": true, "public": true})
	chosen := branchFromResult(t, f.app, f.create(t, `{"name":"hello-big","ref":"big","tier":"`+bigger.Id+`"}`))
	if chosen.GetString("tier") != bigger.Id {
		t.Fatalf("tier = %s", chosen.GetString("tier"))
	}
	otherPool := mustCreate(t, f.app, "runner_pools", map[string]any{"name": "elsewhere", "cpu_overcommit": 1, "memory_overcommit": 1})
	elsewhere := mustCreate(t, f.app, "tiers", map[string]any{"name": "o1", "pool": otherPool.Id, "cpu": 0.25, "memory_mb": 256, "enabled": true, "public": true})
	moved := f.create(t, `{"name":"hello-moved","ref":"moved","tier":"`+elsewhere.Id+`"}`)
	if moved.status != 400 || !strings.Contains(string(moved.body), "same machines") {
		t.Fatalf("other pool: %d %s", moved.status, moved.body)
	}
}

func TestCreateBranchRefusals(t *testing.T) {
	f := newBranchFixture(t)
	branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	staging, _ := f.app.FindFirstRecordByData("services", "name", "hello-staging")

	cases := []struct {
		name, body string
		status     int
		want       string
	}{
		{"no prefix", `{"name":"staging","ref":"x"}`, 400, "starts with hello-"},
		{"prefix only", `{"name":"hello-","ref":"x"}`, 400, "starts with hello-"},
		{"no ref", `{"name":"hello-x"}`, 400, "Enter the Git branch"},
		{"ref deployed by the parent", `{"name":"hello-x","ref":"master"}`, 400, "already deployed by hello."},
		{"ref deployed by a branch", `{"name":"hello-x","ref":"staging"}`, 400, "already deployed by hello-staging."},
		{"name taken", `{"name":"hello-staging","ref":"other"}`, 400, ""},
		{"no network", `{"name":"hello-x","ref":"x","join_network":true}`, 400, "isn't in a network"},
		{"unknown volume", `{"name":"hello-x","ref":"x","volumes":{"nope":{"data":"empty"}}}`, 400, "Choose among hello's volumes."},
		{"bad data", `{"name":"hello-x","ref":"x","volumes":{"` + f.volume.Id + `":{"data":"clone"}}}`, 400, "empty or copied"},
		{"copy too small", `{"name":"hello-x","ref":"x","volumes":{"` + f.volume.Id + `":{"data":"copy","size_mb":100}}}`, 400, "needs at least 116 MB"},
		{"copy without a runner able to", `{"name":"hello-x","ref":"x","volumes":{"` + f.volume.Id + `":{"data":"copy","size_mb":200}}}`, 503, "can't be copied right now"},
		{"new variable without a value", `{"name":"hello-x","ref":"x","env":[{"key":"NOPE"}]}`, 400, "NOPE needs a value."},
		{"immutable changed", `{"name":"hello-x","ref":"x","env":[{"key":"LOCKED","value":"other"}]}`, 400, "LOCKED can't be changed"},
	}
	for _, c := range cases {
		res := f.create(t, c.body)
		if res.status != c.status || !strings.Contains(string(res.body), c.want) {
			t.Errorf("%s: %d %s", c.name, res.status, res.body)
		}
	}
	res := jsonRequest(t, f.base, "POST", "/api/services/"+staging.Id+"/branches", f.token, `{"name":"hello-staging-x","ref":"x"}`)
	if res.status != 400 || !strings.Contains(string(res.body), "A branch can't have branches.") {
		t.Errorf("branch of a branch: %d %s", res.status, res.body)
	}
	if n, _ := f.app.CountRecords("services", dbx.HashExp{"parent": f.parent.Id}); n != 1 {
		t.Fatalf("refused branches were created: %d", n)
	}
}

func TestBranchRules(t *testing.T) {
	f := newBranchFixture(t)
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	reload := func(r *core.Record) *core.Record {
		r, _ = f.app.FindRecordById("services", r.Id)
		return r
	}
	mustFail := func(name string, r *core.Record, want string) {
		t.Helper()
		err := f.app.Save(r)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", name, err)
		}
	}

	parent := reload(f.parent)
	parent.Set("name", "renamed")
	mustFail("rename", parent, "name can't be changed")

	branch := reload(b)
	branch.Set("repo_url", "https://git.example.com/other.git")
	mustFail("branch repo", branch, sameRepositoryMessage)

	parent = reload(f.parent)
	parent.Set("repo_url", "https://git.example.com/other.git")
	mustFail("parent repo", parent, sameRepositoryMessage)

	switchRes := jsonRequest(t, f.base, "PATCH", "/api/collections/services/records/"+f.parent.Id, f.token,
		`{"git_provider":"github","git_installation":"99","git_repo_id":"456","ref":""}`)
	if switchRes.status != 400 || !strings.Contains(string(switchRes.body), "branches") {
		t.Fatalf("parent source switch: %d %s", switchRes.status, switchRes.body)
	}
	switchRes = jsonRequest(t, f.base, "PATCH", "/api/collections/services/records/"+b.Id, f.token,
		`{"git_provider":"github","git_installation":"99","git_repo_id":"456","ref":""}`)
	if switchRes.status != 400 || !strings.Contains(string(switchRes.body), "branch") {
		t.Fatalf("branch source switch: %d %s", switchRes.status, switchRes.body)
	}

	branch = reload(b)
	branch.Set("ref", "master")
	mustFail("branch ref taken by the parent", branch, "already deployed by hello.")

	parent = reload(f.parent)
	parent.Set("ref", "staging")
	mustFail("parent ref taken by a branch", parent, "already deployed by hello-staging.")

	if err := f.app.Delete(reload(f.parent)); err == nil || !strings.Contains(err.Error(), "Delete this service's branches first.") {
		t.Errorf("delete parent: %v", err)
	}

	// A Git secret switched on the parent applies to its branches; one set on a branch is refused.
	res := jsonRequest(t, f.base, "POST", "/api/namespaces/"+f.parent.GetString("namespace")+"/secrets", f.token,
		`{"kind":"git_https","name":"Git","username":"erin","password":"pw"}`)
	var secret struct {
		ID string `json:"id"`
	}
	if res.status != 200 || json.Unmarshal(res.body, &secret) != nil {
		t.Fatalf("secret: %d %s", res.status, res.body)
	}
	branch = reload(b)
	branch.Set("git_secret", secret.ID)
	mustFail("branch secret", branch, sameRepositoryMessage)
	parent = reload(f.parent)
	parent.Set("git_secret", secret.ID)
	if err := f.app.Save(parent); err != nil {
		t.Fatal(err)
	}
	if reload(b).GetString("git_secret") != secret.ID {
		t.Fatal("the branch didn't follow its parent's Git secret")
	}
	var rel api.Release
	if err := gitCredentials(f.app, reload(b), &rel); err != nil || rel.GitPassword != "pw" {
		t.Fatalf("branch credentials = %q, %v", rel.GitPassword, err)
	}

	// Users can't make a service a branch, or move one, through the records API.
	res = jsonRequest(t, f.base, "PATCH", "/api/collections/services/records/"+b.Id, f.token, `{"parent":""}`)
	if res.status != 200 || reload(b).GetString("parent") != f.parent.Id {
		t.Fatalf("parent changed through the API: %d %s", res.status, res.body)
	}

	// Once its branches are gone, the parent can be deleted.
	if err := f.app.Delete(reload(b)); err != nil {
		t.Fatal(err)
	}
	if err := f.app.Delete(reload(f.parent)); err != nil {
		t.Fatalf("delete parent without branches: %v", err)
	}
}

func TestBranchReleaseSharesGitStore(t *testing.T) {
	f := newBranchFixture(t)
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	rels, _ := f.app.FindAllRecords("releases", dbx.HashExp{"service": b.Id})
	if len(rels) != 1 {
		t.Fatalf("branch releases = %d", len(rels))
	}
	snap, err := snapshot(f.app, f.runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, r := range snap.Releases {
		if r.ServiceID != b.Id {
			continue
		}
		found = true
		if r.GitStore != f.parent.Id || strings.Join(r.WatchRefs, ",") != "master,staging" || r.Ref != "staging" {
			t.Fatalf("branch release = %+v", r)
		}
	}
	if !found {
		t.Fatal("no branch release in the snapshot")
	}

	// A fetch that misses staging flags the branch; one that finds it clears the flag.
	report := func(missing ...string) {
		t.Helper()
		rel, _ := f.app.FindRecordById("releases", rels[0].Id)
		if err := applyReleaseStatus(context.Background(), f.app, rel, api.ReleaseStatus{Status: "checking_out", RefsChecked: true, MissingRefs: missing}); err != nil {
			t.Fatal(err)
		}
	}
	report("staging")
	if b, _ = f.app.FindRecordById("services", b.Id); b.GetDateTime("ref_missing_since").IsZero() {
		t.Fatal("missing branch not flagged")
	}
	if p, _ := f.app.FindRecordById("services", f.parent.Id); !p.GetDateTime("ref_missing_since").IsZero() {
		t.Fatal("the parent's branch was flagged")
	}
	report()
	if b, _ = f.app.FindRecordById("services", b.Id); !b.GetDateTime("ref_missing_since").IsZero() {
		t.Fatal("flag not cleared")
	}
}

func TestBranchCopiedVolumeHoldsCells(t *testing.T) {
	f := newBranchFixture(t)
	client := dialRunner(t, f.p)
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
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{
		ProtocolVersions: []uint32{1}, Capabilities: []runnerv1.Capability{runnerv1.Capability_CAPABILITY_VOLUME_COPY},
	}}}); err != nil {
		t.Fatal(err)
	}
	recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetSnapshot() != nil })

	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging","volumes":{"`+f.volume.Id+`":{"data":"copy","size_mb":200}}}`))
	vols, _ := f.app.FindAllRecords("volumes", dbx.HashExp{"service": b.Id})
	if len(vols) != 1 || vols[0].GetString("copy_from") != f.volume.Id || vols[0].GetString("status") != "pending" {
		t.Fatalf("copied volume = %+v", vols)
	}
	snap, err := snapshot(f.app, f.runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var copyFrom string
	for _, v := range snap.Volumes {
		if v.ID == vols[0].Id {
			copyFrom = v.CopyFrom
		}
	}
	if copyFrom != f.volume.Id {
		t.Fatalf("snapshot copy_from = %q", copyFrom)
	}

	// Deployed, the branch still runs no cell until its copy is done.
	rel := mustCreate(t, f.app, "releases", map[string]any{"service": b.Id, "namespace": b.GetString("namespace"), "version": 9, "status": "ready", "runner": f.runner.Id, "commit_sha": "abc", "port": 3000})
	if err := setRelease(f.app, b.Id, rel); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.app.CountRecords("cells", dbx.HashExp{"service": b.Id}); n != 0 {
		t.Fatalf("cells before the copy finished: %d", n)
	}
	if err := applyVolumeStatus(context.Background(), f.app, vols[0], api.VolumeStatus{Status: "ready", UsedBytes: 100 << 20}); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.app.CountRecords("cells", dbx.HashExp{"service": b.Id}); n != 1 {
		t.Fatalf("cells after the copy: %d", n)
	}
}

func TestRepositoryCheck(t *testing.T) {
	f := newBranchFixture(t)
	var probes []api.GitProbe
	f.p.probeRepo = func(_ context.Context, _ string, probe api.GitProbe) (api.GitProbeResult, error) {
		probes = append(probes, probe)
		if probe.Ref == "missing" {
			return api.GitProbeResult{Message: "No branch or tag named missing in the repository."}, nil
		}
		return api.GitProbeResult{OK: true}, nil
	}
	res := f.create(t, `{"name":"hello-x","ref":"missing"}`)
	if res.status != 400 || !strings.Contains(string(res.body), "No branch or tag named missing") {
		t.Fatalf("missing ref: %d %s", res.status, res.body)
	}
	if len(probes) != 1 || probes[0].RepoURL != "https://git.example.com/hello.git" || probes[0].NamespaceID != f.parent.GetString("namespace") {
		t.Fatalf("probes = %+v", probes)
	}

	// Through the records API: a changed ref is checked, an unrelated change isn't.
	path := "/api/collections/services/records/" + f.parent.Id
	if res := jsonRequest(t, f.base, "PATCH", path, f.token, `{"ref":"missing"}`); res.status != 400 || !strings.Contains(string(res.body), "No branch or tag") {
		t.Fatalf("records API ref: %d %s", res.status, res.body)
	}
	before := len(probes)
	if res := jsonRequest(t, f.base, "PATCH", path, f.token, `{"entrypoint":"./bin/other"}`); res.status != 200 || len(probes) != before {
		t.Fatalf("unrelated change: %d %s, %d probes", res.status, res.body, len(probes)-before)
	}
	// A full commit SHA can only be checked by fetching, so only the repository is.
	sha := strings.Repeat("a", 40)
	if res := jsonRequest(t, f.base, "PATCH", path, f.token, `{"ref":"`+sha+`"}`); res.status != 200 || probes[len(probes)-1].Ref != "" {
		t.Fatalf("commit ref: %d %s %+v", res.status, res.body, probes[len(probes)-1])
	}
}

func TestRepositoryCheckThroughRunner(t *testing.T) {
	f := newBranchFixture(t)
	f.p.probeRepo = f.p.probeViaRunner
	svc, _ := f.app.FindRecordById("services", f.parent.Id)

	// No runner connected: nothing can check, so nothing is created.
	err := f.p.checkRepository(context.Background(), f.app, svc, "https://git.example.com/hello.git", "staging")
	if err == nil || !strings.Contains(err.Error(), "Repository checks are unavailable") {
		t.Fatalf("no runner: %v", err)
	}

	client := dialRunner(t, f.p)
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
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_Hello{Hello: &runnerv1.Hello{
		ProtocolVersions: []uint32{1}, Capabilities: []runnerv1.Capability{runnerv1.Capability_CAPABILITY_GIT_PROBE},
	}}}); err != nil {
		t.Fatal(err)
	}
	recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetSnapshot() != nil })

	done := make(chan error, 1)
	go func() {
		done <- f.p.checkRepository(context.Background(), f.app, svc, "https://git.example.com/hello.git", "staging")
	}()
	probe := recvControl(t, ctx, stream, func(msg *runnerv1.BackendToRunner) bool { return msg.GetGitProbe() != nil }).GetGitProbe()
	if probe.GetRepoUrl() != "https://git.example.com/hello.git" || probe.GetRef() != "staging" || probe.GetNamespaceId() != svc.GetString("namespace") {
		t.Fatalf("probe = %+v", probe)
	}
	if err := stream.Send(&runnerv1.RunnerToBackend{Body: &runnerv1.RunnerToBackend_GitProbeResult{GitProbeResult: &runnerv1.GitProbeResult{
		RequestId: probe.GetRequestId(), Message: "Repository not found. Check the URL, and add credentials if the repository is private.",
	}}}); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "Repository not found") {
		t.Fatalf("probe result: %v", err)
	}
}

func TestWebhookFlagsDeletedBranch(t *testing.T) {
	f := newBranchFixture(t)
	push := webhookPush{branchDeleted: true, ignored: "The branch was deleted."}
	hook := mustCreate(t, f.app, "webhooks", map[string]any{"service": f.parent.Id, "namespace": f.parent.GetString("namespace"), "kind": "generic", "secret": "s"})
	if _, _, err := deliverWebhook(f.app, hook, f.parent, push); err != nil {
		t.Fatal(err)
	}
	if svc, _ := f.app.FindRecordById("services", f.parent.Id); svc.GetDateTime("ref_missing_since").IsZero() {
		t.Fatal("deleted branch not flagged")
	}
	push = webhookPush{branchPushed: true, ignored: "Not the service's branch."}
	if _, _, err := deliverWebhook(f.app, hook, f.parent, push); err != nil {
		t.Fatal(err)
	}
	if svc, _ := f.app.FindRecordById("services", f.parent.Id); !svc.GetDateTime("ref_missing_since").IsZero() {
		t.Fatal("pushed branch still flagged")
	}
}

func TestServiceNameLimits(t *testing.T) {
	f := newBranchFixture(t)
	named := func(name string) error {
		return f.app.Save(func() *core.Record {
			col, _ := f.app.FindCollectionByNameOrId("services")
			r := core.NewRecord(col)
			for _, k := range []string{"namespace", "type", "runtime", "tier", "entrypoint"} {
				r.Set(k, f.parent.Get(k))
			}
			r.Set("repo_url", "https://git.example.com/long.git")
			r.Set("name", name)
			return r
		}())
	}
	if err := named(strings.Repeat("a", 51)); err == nil || !strings.Contains(err.Error(), "at most 50") {
		t.Fatalf("51 characters: %v", err)
	}
	long := strings.Repeat("b", 50)
	if err := named(long); err != nil {
		t.Fatalf("50 characters: %v", err)
	}
	parent, err := f.app.FindFirstRecordByData("services", "name", long)
	if err != nil {
		t.Fatal(err)
	}
	branch := func(suffix string) fileHTTPResult {
		return jsonRequest(t, f.base, "POST", "/api/services/"+parent.Id+"/branches", f.token, `{"name":"`+long+"-"+suffix+`","ref":"`+suffix+`"}`)
	}
	// A branch can take the whole 63-character label: 50, a hyphen, and 12 more.
	if res := branch(strings.Repeat("c", 13)); res.status != 400 {
		t.Fatalf("64 characters: %d %s", res.status, res.body)
	}
	b := branchFromResult(t, f.app, branch(strings.Repeat("c", 12)))
	if len(b.GetString("name")) != 63 {
		t.Fatalf("branch name = %q", b.GetString("name"))
	}
	// A 63-character name is still a service hostname.
	if name, slug, ok := serviceNames(b.GetString("name")+".erin.apps.example.com", "apps.example.com"); !ok || name != b.GetString("name") || slug != "erin" {
		t.Fatalf("hostname: %q %q %v", name, slug, ok)
	}
}

func TestResetRepository(t *testing.T) {
	f := newBranchFixture(t)
	b := branchFromResult(t, f.app, f.create(t, `{"name":"hello-staging","ref":"staging"}`))
	if _, err := newUser(t, f.app, "outsider"); err != nil {
		t.Fatal(err)
	}
	out := jsonRequest(t, f.base, "POST", "/api/services/"+f.parent.Id+"/repo/reset", userToken(t, f.app, "outsider"), "")
	if out.status != 404 {
		t.Fatalf("outsider: %d %s", out.status, out.body)
	}
	reset := jsonRequest(t, f.base, "POST", "/api/services/"+b.Id+"/repo/reset", f.token, "")
	if reset.status != 204 {
		t.Fatalf("reset from a branch: %d %s", reset.status, reset.body)
	}
	parent, _ := f.app.FindRecordById("services", f.parent.Id)
	if parent.GetInt("git_generation") != 1 || parent.GetInt("git_cloned_generation") != 0 {
		t.Fatalf("generation = %d, cloned = %d", parent.GetInt("git_generation"), parent.GetInt("git_cloned_generation"))
	}
	if b, _ := f.app.FindRecordById("services", b.Id); b.GetInt("git_generation") != 0 {
		t.Fatal("a branch stored its own generation")
	}
	if err := applyGitGeneration(f.app, f.runner.Id, f.parent.Id, 9, ""); err != nil {
		t.Fatal(err)
	}
	parent, _ = f.app.FindRecordById("services", f.parent.Id)
	if gens := runnerGenerations(parent); gens[f.runner.Id] != 0 {
		t.Fatalf("a generation the service did not ask for was stored: %v", gens)
	}
	if err := applyGitGeneration(f.app, f.runner.Id, f.parent.Id, 1, "Authentication failed."); err != nil {
		t.Fatal(err)
	}
	parent, _ = f.app.FindRecordById("services", f.parent.Id)
	if parent.GetString("git_reset_error") != "Authentication failed." {
		t.Fatalf("error = %q", parent.GetString("git_reset_error"))
	}
	if gens := runnerGenerations(parent); gens[f.runner.Id] != 0 {
		t.Fatalf("a failed fetch was counted: %v", gens)
	}
	waiting := api.Repo{NamespaceID: parent.GetString("namespace"), ServiceID: parent.Id}
	if err := attachGitReset(f.app, &waiting, f.runner.Id); err != nil {
		t.Fatal(err)
	}
	if waiting.RepoURL == "" {
		t.Fatal("a failed fetch stopped the URL")
	}
	if err := applyGitGeneration(f.app, f.runner.Id, f.parent.Id, 1, ""); err != nil {
		t.Fatal(err)
	}
	parent, _ = f.app.FindRecordById("services", f.parent.Id)
	if gens := runnerGenerations(parent); gens[f.runner.Id] != 1 || parent.GetString("git_reset_error") != "" {
		t.Fatalf("cloned = %v, error = %q", gens, parent.GetString("git_reset_error"))
	}
	done := api.Repo{NamespaceID: parent.GetString("namespace"), ServiceID: parent.Id}
	if err := attachGitReset(f.app, &done, f.runner.Id); err != nil {
		t.Fatal(err)
	}
	if done.RepoURL != "" {
		t.Fatal("the runner that fetched still receives the repository URL")
	}
	other := api.Repo{NamespaceID: parent.GetString("namespace"), ServiceID: parent.Id}
	if err := attachGitReset(f.app, &other, "otherrunner00001"); err != nil {
		t.Fatal(err)
	}
	if other.RepoURL == "" || other.GitGeneration != 1 {
		t.Fatalf("another runner was told the reset was done: %+v", other)
	}
	patched := jsonRequest(t, f.base, "PATCH", "/api/collections/services/records/"+f.parent.Id, f.token, `{"git_generation":4,"git_cloned_generation":4,"git_runner_generations":{"x":9},"git_reset_error":"no"}`)
	if patched.status != 200 {
		t.Fatalf("update: %d %s", patched.status, patched.body)
	}
	parent, _ = f.app.FindRecordById("services", f.parent.Id)
	if parent.GetInt("git_generation") != 1 || runnerGenerations(parent)[f.runner.Id] != 1 || parent.GetString("git_reset_error") != "" {
		t.Fatalf("update stored generation %d cloned %v error %q", parent.GetInt("git_generation"), runnerGenerations(parent), parent.GetString("git_reset_error"))
	}
	tier, err := f.app.FindRecordById("tiers", parent.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	tier.Set("enabled", false)
	if err := f.app.SaveNoValidate(tier); err != nil {
		t.Fatal(err)
	}
	again := jsonRequest(t, f.base, "POST", "/api/services/"+f.parent.Id+"/repo/reset", f.token, "")
	if again.status != 204 {
		t.Fatalf("reset with the tier disabled: %d %s", again.status, again.body)
	}
}

func runnerGenerations(root *core.Record) map[string]int64 {
	gens := map[string]int64{}
	_ = root.UnmarshalJSONField("git_runner_generations", &gens)
	return gens
}
