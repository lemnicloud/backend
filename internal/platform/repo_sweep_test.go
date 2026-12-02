package platform

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
)

func sweepFixture(t *testing.T) (*core.Record, *core.Record, func(map[string][]string, time.Time) *core.Record, core.App) {
	t.Helper()
	app, svc, _ := domainFixture(t)
	runner := mustCreate(t, app, "runners", map[string]any{"name": "sweep", "pool": firstPool(t, app), "status": "ready", "password": "0123456789abcdef", "passwordConfirm": "0123456789abcdef"})
	report := func(datasets map[string][]string, at time.Time) *core.Record {
		t.Helper()
		r, err := app.FindRecordById("runners", runner.Id)
		if err != nil {
			t.Fatal(err)
		}
		usage := map[string]api.RepoDisk{}
		for ns, ds := range datasets {
			usage[ns] = api.RepoDisk{Datasets: ds}
		}
		r.Set("repo_usage", usage)
		r.Set("last_heartbeat", at.UTC().Format("2006-01-02 15:04:05.000Z"))
		if err := app.Save(r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	return svc, runner, report, app
}

func firstPool(t *testing.T, app core.App) string {
	t.Helper()
	pools, err := app.FindAllRecords("runner_pools")
	if err != nil || len(pools) == 0 {
		t.Fatalf("pools: %d, %v", len(pools), err)
	}
	return pools[0].Id
}

func repoDrops(t *testing.T, app core.App, runnerID string) []api.ServiceDrop {
	t.Helper()
	r, err := app.FindRecordById("runners", runnerID)
	if err != nil {
		t.Fatal(err)
	}
	s := &api.WatchResponse{}
	if err := fillServiceDrops(app, s, r); err != nil {
		t.Fatal(err)
	}
	return s.ServiceDrops
}

func TestSnapshotDropsUnusedCheckouts(t *testing.T) {
	app := newApp(t)
	svc, current, runner := deployFixture(t, app, 1)
	if err := setRelease(app, svc.Id, current); err != nil {
		t.Fatal(err)
	}
	current.Set("dataset", "keep")
	current.Set("tree", current.Id)
	if err := app.Save(current); err != nil {
		t.Fatal(err)
	}
	old := mustCreate(t, app, "releases", map[string]any{"service": svc.Id, "namespace": svc.GetString("namespace"), "version": 2, "status": "ready", "runner": runner.Id, "dataset": "keep"})
	old.Set("tree", old.Id)
	if err := app.Save(old); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshot(app, runner.Id)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, d := range snap.Drops {
		if d.ID == old.Id {
			found = true
		}
		if d.ID == current.Id {
			t.Fatal("the running checkout was dropped")
		}
	}
	if !found {
		t.Fatalf("old checkout not dropped: %+v", snap.Drops)
	}
}

func TestRepoSweep(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	ns := svc.GetString("namespace")
	const orphan = "orphanaaaaaaaaa"
	start := time.Now()
	report(map[string][]string{ns: {svc.Id, orphan}}, start)

	sweep := func(at time.Time) {
		t.Helper()
		report(map[string][]string{ns: {svc.Id, orphan}}, at)
		if err := sweepRepoDatasets(app, at); err != nil {
			t.Fatal(err)
		}
	}
	revBefore := revision(t, app)
	sweep(start)
	d := repoDrops(t, app, runner.Id)
	if len(d) != 1 || d[0].NamespaceID != ns || d[0].ServiceID != orphan {
		t.Fatalf("drops = %+v", d)
	}
	if revision(t, app) == revBefore {
		t.Fatal("a new drop didn't give the runner a new revision")
	}

	// Gone from the runner's report: the entry clears.
	at := start.Add(time.Hour)
	report(map[string][]string{ns: {svc.Id}}, at)
	if err := sweepRepoDatasets(app, at); err != nil {
		t.Fatal(err)
	}
	if d := repoDrops(t, app, runner.Id); len(d) != 0 {
		t.Fatalf("drops after it's gone = %+v", d)
	}
	r, _ := app.FindRecordById("runners", runner.Id)
	if got := r.GetString("repo_orphans"); got != "{}" {
		t.Fatalf("orphans = %s", got)
	}
}

func TestRepoSweepKeepsWhatItKnows(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	ns := svc.GetString("namespace")
	start := time.Now()
	// A service's own dataset is never an orphan, even much later.
	report(map[string][]string{ns: {svc.Id}}, start.Add(48*time.Hour))
	if err := sweepRepoDatasets(app, start.Add(48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	r, _ := app.FindRecordById("runners", runner.Id)
	if got := r.GetString("repo_orphans"); got != "" && got != "{}" && got != "null" {
		t.Fatalf("orphans = %s", got)
	}
	// The same id under another namespace isn't that service's dataset.
	report(map[string][]string{"othernamespace0": {svc.Id}}, start)
	if err := sweepRepoDatasets(app, start); err != nil {
		t.Fatal(err)
	}
	r, _ = app.FindRecordById("runners", runner.Id)
	if got := r.GetString("repo_orphans"); got == "" || got == "{}" {
		t.Fatal("a dataset in the wrong namespace wasn't noticed")
	}
}

func TestRepoSweepSkipsStaleRunners(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	ns := svc.GetString("namespace")
	start := time.Now()
	report(map[string][]string{ns: {"orphanaaaaaaaaa"}}, start)
	if err := sweepRepoDatasets(app, start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	r, _ := app.FindRecordById("runners", runner.Id)
	if got := r.GetString("repo_orphans"); got != "" && got != "null" {
		t.Fatalf("a stale report was used: %s", got)
	}
}

func TestRepoSweepCanBeTurnedOff(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	ns := svc.GetString("namespace")
	const orphan = "orphanaaaaaaaaa"
	start := time.Now()
	sweep := func(at time.Time) {
		t.Helper()
		report(map[string][]string{ns: {orphan}}, at)
		if err := sweepRepoDatasets(app, at); err != nil {
			t.Fatal(err)
		}
	}
	sweep(start)
	if len(repoDrops(t, app, runner.Id)) != 1 {
		t.Fatal("not dropped")
	}
	// Turning it off stops a drop already decided, at the next snapshot.
	off := mustCreate(t, app, "platform_config", map[string]any{"key": repoSweepKey, "scope": "global", "value": false})
	if d := repoDrops(t, app, runner.Id); len(d) != 0 {
		t.Fatalf("drops while off = %+v", d)
	}
	sweep(start.Add(time.Hour))
	r, _ := app.FindRecordById("runners", runner.Id)
	if got := r.GetString("repo_drops"); got != "null" && got != "[]" && got != "" {
		t.Fatalf("drops stored while off = %s", got)
	}
	if err := app.Delete(off); err != nil {
		t.Fatal(err)
	}
	// Back on, the same dataset is dropped again: it's still been orphaned all along.
	sweep(start.Add(2 * time.Hour))
	if len(repoDrops(t, app, runner.Id)) != 1 {
		t.Fatal("not dropped once back on")
	}
}

func TestRepoSweepLimitsDrops(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	ns := svc.GetString("namespace")
	var many []string
	for i := range repoSweepMaxDrops + 5 {
		many = append(many, fmt.Sprintf("orphan%09d", i))
	}
	start := time.Now()
	report(map[string][]string{ns: many}, start)
	if err := sweepRepoDatasets(app, start); err != nil {
		t.Fatal(err)
	}
	if d := repoDrops(t, app, runner.Id); len(d) != repoSweepMaxDrops {
		t.Fatalf("drops = %d", len(d))
	}
}

func TestSnapshotRechecksDrops(t *testing.T) {
	svc, runner, _, app := sweepFixture(t)
	r, _ := app.FindRecordById("runners", runner.Id)
	// A stored drop for a service that exists, as after restoring a database.
	r.Set("repo_drops", []string{svc.GetString("namespace") + "/" + svc.Id})
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	if d := repoDrops(t, app, runner.Id); len(d) != 0 {
		t.Fatalf("drops = %+v", d)
	}
}

func TestRepoSweepDeletedNamespaceRoot(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	const gone, child = "gonenamespaceaa", "orphanaaaaaaaaa"
	start := time.Now()
	sweep := func(at time.Time, datasets []string) *api.WatchResponse {
		t.Helper()
		report(map[string][]string{gone: datasets, svc.GetString("namespace"): {svc.Id}}, at)
		if err := sweepRepoDatasets(app, at); err != nil {
			t.Fatal(err)
		}
		r, _ := app.FindRecordById("runners", runner.Id)
		s := &api.WatchResponse{}
		if err := fillServiceDrops(app, s, r); err != nil {
			t.Fatal(err)
		}
		return s
	}
	// The child goes on the sweep that first sees it. The root waits until none are left.
	s := sweep(start, []string{child})
	if len(s.ServiceDrops) != 1 || len(s.NamespaceDrops) != 0 {
		t.Fatalf("with a child: %+v %+v", s.ServiceDrops, s.NamespaceDrops)
	}
	s = sweep(start.Add(time.Hour), nil)
	if len(s.ServiceDrops) != 0 || len(s.NamespaceDrops) != 1 || s.NamespaceDrops[0] != gone {
		t.Fatalf("empty: %+v %+v", s.ServiceDrops, s.NamespaceDrops)
	}
	// A live namespace's root is never a candidate, even empty.
	for _, d := range s.NamespaceDrops {
		if d == svc.GetString("namespace") {
			t.Fatal("dropped a live namespace")
		}
	}
	// A restored database brings the namespace back before the snapshot is built.
	r, _ := app.FindRecordById("runners", runner.Id)
	ns, _ := app.FindRecordById("namespaces", svc.GetString("namespace"))
	r.Set("repo_drops", []string{ns.Id})
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	s = &api.WatchResponse{}
	if err := fillServiceDrops(app, s, r); err != nil {
		t.Fatal(err)
	}
	if len(s.NamespaceDrops) != 0 {
		t.Fatalf("drops = %+v", s.NamespaceDrops)
	}
}

// A namespace that still exists but has nothing on a runner leaves an empty root there that
// no snapshot sends a key for, so after a reboot it stays locked for good.
func TestRepoSweepIdleNamespaceRoot(t *testing.T) {
	svc, runner, report, app := sweepFixture(t)
	idle := mustCreate(t, app, "namespaces", map[string]any{"slug": "idle", "kind": "shared"})
	start := time.Now()
	sweep := func(at time.Time) *api.WatchResponse {
		t.Helper()
		report(map[string][]string{idle.Id: nil, svc.GetString("namespace"): {svc.Id}}, at)
		if err := sweepRepoDatasets(app, at); err != nil {
			t.Fatal(err)
		}
		r, _ := app.FindRecordById("runners", runner.Id)
		s, err := snapshot(app, r.Id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	if s := sweep(start); !slices.Equal(s.NamespaceDrops, []string{idle.Id}) {
		t.Fatalf("idle: %+v", s.NamespaceDrops)
	}

	// A volume on this runner keeps them, and its key with them, until it's deleted.
	vol := mustCreate(t, app, "volumes", map[string]any{"namespace": idle.Id, "name": "data", "pool": firstPool(t, app), "size_mb": 1, "runner": runner.Id})
	if s := sweep(start.Add(time.Hour)); len(s.NamespaceDrops) != 0 {
		t.Fatalf("with a volume: %+v", s.NamespaceDrops)
	}
	vol, err := app.FindRecordById("volumes", vol.Id)
	if err != nil {
		t.Fatal(err)
	}
	vol.Set("status", "ready")
	vol.Set("desired_state", "deleted")
	if err := app.Save(vol); err != nil {
		t.Fatal(err)
	}
	// Until the runner has destroyed it, the volume is still in the snapshot.
	if s := sweep(start.Add(2 * time.Hour)); len(s.NamespaceDrops) != 0 {
		t.Fatalf("volume being destroyed: %+v", s.NamespaceDrops)
	}
	if err := app.Delete(vol); err != nil {
		t.Fatal(err)
	}
	if s := sweep(start.Add(3 * time.Hour)); !slices.Equal(s.NamespaceDrops, []string{idle.Id}) {
		t.Fatalf("volume destroyed: %+v", s.NamespaceDrops)
	}

	// A service, even one with nothing on this runner, keeps them too.
	var ok bool
	ok, err = namespaceIdleOnRunner(app, svc.GetString("namespace"), runner.Id)
	if err != nil || ok {
		t.Fatalf("a namespace with a service is idle: %v %v", ok, err)
	}

	// A key in the snapshot keeps a stored drop from going out.
	r, _ := app.FindRecordById("runners", runner.Id)
	ns := svc.GetString("namespace")
	r.Set("repo_drops", []string{ns})
	if err := app.Save(r); err != nil {
		t.Fatal(err)
	}
	s := &api.WatchResponse{NamespaceKeys: []api.NamespaceKey{{NamespaceID: ns}}}
	if err := fillServiceDrops(app, s, r); err != nil {
		t.Fatal(err)
	}
	if len(s.NamespaceDrops) != 0 {
		t.Fatalf("with a key: %+v", s.NamespaceDrops)
	}
}
