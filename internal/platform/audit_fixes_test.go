package platform

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"google.golang.org/grpc/peer"
)

// B13: a webhook stops deploying once its creator is disabled or loses write access.
func TestWebhookChecksItsCreator(t *testing.T) {
	f := newWebhookFixture(t)
	id, secret := f.createHook(t, webhookGitHub)
	hook, _ := f.app.FindRecordById("webhooks", id)
	user, err := f.app.FindRecordById("users", hook.GetString("created_by"))
	if err != nil {
		t.Fatal(err)
	}
	user.Set("approved", false)
	if err := f.app.Save(user); err != nil {
		t.Fatal(err)
	}
	if status, out := f.push(t, id, secret, "c1", shaA); status != 403 {
		t.Fatalf("disabled creator: %d %v", status, out)
	}
	user.Set("approved", true)
	if err := f.app.Save(user); err != nil {
		t.Fatal(err)
	}
	ns, _ := f.app.FindRecordById("namespaces", f.svc.GetString("namespace"))
	var writers []string
	for _, w := range ns.GetStringSlice("writers") {
		if w != user.Id {
			writers = append(writers, w)
		}
	}
	ns.Set("writers", writers)
	if err := f.app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if status, out := f.push(t, id, secret, "c2", shaA); status != 403 {
		t.Fatalf("creator without write access: %d %v", status, out)
	}
}

// B11 and B12: users can't pick a tier that isn't public, or put a volume in a pool
// without a public tier.
func TestPrivateTiersAndPoolsAreRefused(t *testing.T) {
	f := newWebhookFixture(t)
	erin := map[string]string{"Authorization": userToken(t, f.app, "erin")}
	tier, err := f.app.FindRecordById("tiers", f.svc.GetString("tier"))
	if err != nil {
		t.Fatal(err)
	}
	private := core.NewRecord(tier.Collection())
	for k, v := range tier.FieldsData() {
		if k != "id" && k != "created" && k != "updated" {
			private.Set(k, v)
		}
	}
	private.Set("name", tier.GetString("name")+"-private")
	private.Set("public", false)
	if err := f.app.Save(private); err != nil {
		t.Fatal(err)
	}
	url := "/api/collections/services/records/" + f.svc.Id
	if status, out, _ := f.call(t, "PATCH", url, erin, `{"tier":"`+private.Id+`"}`); status != 400 {
		t.Fatalf("private tier: %d %v", status, out)
	}
	if !publicTier(f.app, tier.Id) || publicTier(f.app, private.Id) {
		t.Fatal("publicTier")
	}

	pool := tierPool(f.app, tier)
	if !publicPool(f.app, pool) {
		t.Fatal("the fixture's pool should take volumes")
	}
	poolCol, _ := f.app.FindCollectionByNameOrId("runner_pools")
	hidden := core.NewRecord(poolCol)
	hidden.Set("name", "hidden")
	hidden.Set("cpu_overcommit", 1)
	hidden.Set("memory_overcommit", 1)
	if err := f.app.Save(hidden); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"data","namespace":"` + f.svc.GetString("namespace") + `","pool":"` + hidden.Id + `","size_mb":1024}`
	if status, out, _ := f.call(t, "POST", "/api/collections/volumes/records", erin, body); status != 400 || out["data"].(map[string]any)["pool"] == nil {
		t.Fatalf("hidden pool: %d %v", status, out)
	}
}

// B14: a ticket expires on its own, not only when another shell opens.
func TestShellTicketExpires(t *testing.T) {
	h := newShellHub()
	id, err := h.open("svc", "cell", "runner", "/srv", "/bin/sh")
	if err != nil {
		t.Fatal(err)
	}
	h.sessions[id].created = time.Now().Add(-shellTicketTTL - time.Second)
	if h.connectUser(id, nil) != nil {
		t.Fatal("expired ticket connected")
	}
}

// B15: the auth limit is shared across connections from one address, and idle keys go.
func TestRunnerAuthLimitIgnoresPortAndPrunes(t *testing.T) {
	ctx := func(port int) context.Context {
		return peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: port}})
	}
	if peerIP(ctx(1000)) != "192.0.2.1" || peerIP(ctx(1000)) != peerIP(ctx(2000)) {
		t.Fatal("peerIP keeps the port")
	}
	l := &attemptLimit{hits: map[string][]time.Time{}}
	if !l.allow("a", 1, time.Minute) || l.allow("a", 1, time.Minute) {
		t.Fatal("limit not applied")
	}
	l.hits["old"] = []time.Time{time.Now().Add(-time.Hour)}
	l.lastPrune = time.Now().Add(-time.Hour)
	l.allow("b", 1, time.Minute)
	if _, ok := l.hits["old"]; ok {
		t.Fatal("idle key kept")
	}
}

// B3: heartbeats and balance changes that keep a namespace solvent don't move the storage
// revision; a bucket change and a namespace going overdrawn do.
func TestStorageRevisionIgnoresHeartbeats(t *testing.T) {
	app, ns, runner, volume, _ := directStorageFixture(t)
	p := &Platform{app: app, notifier: newNotifier()}
	p.bindStorageRevision()
	// Fresh copies, as a heartbeat loads them.
	runner, _ = app.FindRecordById("runners", runner.Id)
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	volume, _ = app.FindRecordById("volumes", volume.Id)
	start := p.storageRev.Load()
	runner.Set("last_heartbeat", types.NowDateTime())
	runner.Set("storage_last_contact", types.NowDateTime())
	if err := app.Save(runner); err != nil {
		t.Fatal(err)
	}
	ns.Set("credits", ns.GetFloat("credits")+1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if p.storageRev.Load() != start {
		t.Fatal("heartbeat or credit top-up moved the storage revision")
	}
	volume.Set("public", !volume.GetBool("public"))
	if err := app.Save(volume); err != nil {
		t.Fatal(err)
	}
	if p.storageRev.Load() == start {
		t.Fatal("bucket change didn't move the storage revision")
	}
	before := p.storageRev.Load()
	ns, _ = app.FindRecordById("namespaces", ns.Id)
	ns.Set("credits", -1)
	if err := app.Save(ns); err != nil {
		t.Fatal(err)
	}
	if p.storageRev.Load() == before {
		t.Fatal("going overdrawn didn't move the storage revision")
	}
}

// B3: the policy only carries the namespaces with a bucket on this runner.
func TestStoragePolicySkipsOtherRunners(t *testing.T) {
	app, _, runner, _, _ := directStorageFixture(t)
	policy, err := renderStoragePolicy(app, "otherrunner0000", strings.Repeat("i", 32), "session")
	if err != nil {
		t.Fatal(err)
	}
	if len(policy.Buckets) != 0 || len(policy.Credentials) != 0 {
		t.Fatal("another runner's policy carries this namespace")
	}
	policy, err = renderStoragePolicy(app, runner.Id, strings.Repeat("i", 32), "session")
	if err != nil || len(policy.Buckets) != 1 || len(policy.Credentials) != 1 {
		t.Fatal("this runner's policy is incomplete", err)
	}
}

// B3: a namespace can have at most maxS3KeysPerNamespace S3 keys.
func TestS3KeyCap(t *testing.T) {
	f := newWebhookFixture(t)
	if _, err := f.app.FindFirstRecordByFilter("platform_config", "key='storage.domain'"); err != nil {
		mustCreate(t, f.app, "platform_config", map[string]any{"scope": "global", "key": "storage.domain", "value": "s3.example.com"})
	}
	nsID := f.svc.GetString("namespace")
	for i := 0; i < maxS3KeysPerNamespace; i++ {
		mustCreate(t, f.app, "secrets", map[string]any{"namespace": nsID, "name": fmt.Sprintf("key %d", i), "kind": "s3", "access_key_id": fmt.Sprintf("ac%018d", i), "secret": "x"})
	}
	erin := map[string]string{"Authorization": userToken(t, f.app, "erin")}
	status, out, _ := f.call(t, "POST", "/api/namespaces/"+nsID+"/secrets", erin, `{"kind":"s3","name":"one more"}`)
	if status != 400 || !strings.Contains(fmt.Sprint(out["message"]), "maximum") {
		t.Fatalf("101st key: %d %v", status, out)
	}
}

// B4: a failing host backs off, doubling to a day; success or a domain change clears it.
func TestCertificateBackoff(t *testing.T) {
	m := newEdgeCertificateManager()
	now := time.Now()
	key := "cfg|bad.example.com"
	fail := errors.New("challenge failed")
	if !m.due(key, now) {
		t.Fatal("a new host should be due")
	}
	if wait := m.result(key, now, fail); wait != certificateBackoffMin {
		t.Fatalf("first wait %v", wait)
	}
	if m.due(key, now.Add(time.Minute)) || !m.due(key, now.Add(certificateBackoffMin)) {
		t.Fatal("backoff window wrong")
	}
	if wait := m.result(key, now, fail); wait != 2*certificateBackoffMin {
		t.Fatalf("second wait %v", wait)
	}
	for i := 0; i < 20; i++ {
		m.result(key, now, fail)
	}
	if wait := m.result(key, now, fail); wait != certificateBackoffMax {
		t.Fatalf("capped wait %v", wait)
	}
	m.clearBackoff("bad.example.com")
	if !m.due(key, now) {
		t.Fatal("a domain change didn't clear the backoff")
	}
	m.result(key, now, fail)
	m.result(key, now, nil)
	if !m.due(key, now) {
		t.Fatal("success didn't clear the backoff")
	}
	if !m.skipWildcard("*.a.example.com") || m.skipWildcard("*.a.example.com") {
		t.Fatal("wildcard skip should report once")
	}
}

// B4: jobs run a few at a time, and hosts in backoff are skipped.
func TestCertificateJobsRunConcurrently(t *testing.T) {
	app, err := tests.NewTestApp(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)
	p := &Platform{app: app, edgeCertificates: newEdgeCertificateManager()}
	p.edgeCertificates.result("skipped", time.Now(), errors.New("failed before"))
	var running, peak, ran atomic.Int32
	release := make(chan struct{})
	var jobs []certificateJob
	for i := 0; i < 10; i++ {
		key := fmt.Sprint("host", i)
		if i == 0 {
			key = "skipped"
		}
		jobs = append(jobs, certificateJob{key: key, host: key, kind: "test", run: func(ctx context.Context) error {
			n := running.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			<-release
			running.Add(-1)
			ran.Add(1)
			return nil
		}})
	}
	done := make(chan struct{})
	go func() { p.runCertificateJobs(context.Background(), jobs); close(done) }()
	time.Sleep(100 * time.Millisecond)
	if got := running.Load(); got != certificateWorkers {
		t.Fatalf("running %d at once, want %d", got, certificateWorkers)
	}
	close(release)
	<-done
	if peak.Load() > certificateWorkers || ran.Load() != 9 {
		t.Fatalf("peak %d, ran %d", peak.Load(), ran.Load())
	}
}
