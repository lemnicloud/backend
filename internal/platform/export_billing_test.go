package platform

import (
	"strings"
	"testing"
	"time"

	"angelcloud/backend/api"
	rv "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// startExportFixture dispatches one manual export and returns its backup and snapshot.
func startExportFixture(t *testing.T, f scheduleFixture) (job, run, backup, snapshot *core.Record) {
	t.Helper()
	configureBackupOAuth(t, f.app)
	f.p.runnerRPC().broker.replace(f.runner.Id, func() {}, rv.Capability_CAPABILITY_VOLUME_SNAPSHOTS, rv.Capability_CAPABILITY_VOLUME_BACKUPS, rv.Capability_CAPABILITY_VOLUME_BACKUPS_ZSTD)
	conn := mustCreate(t, f.app, "backup_connections", map[string]any{"namespace": f.ns.Id, "name": "Drive", "provider": "google_drive", "folder_id": "folder", "token": "refresh-canary"})
	now := time.Now().UTC()
	job = f.job(t, "volume.export", now, 0)
	job.Set("config", map[string]any{"connection": conn.Id, "keep_last": 0})
	if err := f.app.Save(job); err != nil {
		t.Fatal(err)
	}
	run, err := f.p.dispatchScheduledJob(job.Id, now, true)
	if err != nil {
		t.Fatal(err)
	}
	if run.GetString("status") != "running" {
		return job, run, nil, nil
	}
	backup, err = f.app.FindRecordById("volume_backups", run.GetString("result_id"))
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err = f.app.FindRecordById("volume_snapshots", backup.GetString("snapshot"))
	if err != nil {
		t.Fatal(err)
	}
	return job, run, backup, snapshot
}

func setExportPrice(t *testing.T, app core.App, price float64) {
	t.Helper()
	mustCreate(t, app, "platform_config", map[string]any{"key": storageExportPriceKey, "scope": "global", "value": price})
}

func TestExportChargesFurthestAttemptOnce(t *testing.T) {
	f := newScheduleFixture(t)
	setExportPrice(t, f.app, 1000)
	_, _, b, snapshot := startExportFixture(t, f)
	report := func(status api.VolumeBackupStatus) {
		t.Helper()
		if err := applyVolumeSnapshotStatuses(f.app, f.volume, []api.VolumeSnapshotStatus{{ID: snapshot.Id, Status: "ready", Backup: &status}}); err != nil {
			t.Fatal(err)
		}
	}
	before := f.ns.GetFloat("credits")
	// First attempt reaches 3 MB, the runner restarts, and the second attempt starts over.
	report(api.VolumeBackupStatus{Status: "running", Archived: 3 * mebibyte})
	report(api.VolumeBackupStatus{Status: "running", Archived: mebibyte})
	report(api.VolumeBackupStatus{Status: "succeeded", FileID: "file-id", Bytes: 900, Archived: 3*mebibyte + 1})
	b, _ = f.app.FindRecordById("volume_backups", b.Id)
	if b.GetInt("archived_bytes") != 3*mebibyte+1 || !b.GetBool("charged") {
		t.Fatalf("backup = archived %d charged %v", b.GetInt("archived_bytes"), b.GetBool("charged"))
	}
	ns, _ := f.app.FindRecordById("namespaces", f.ns.Id)
	if got := before - ns.GetFloat("credits"); got != 4000 {
		t.Fatalf("charged %v, want 4 MB at 1000", got)
	}
	// A late duplicate report changes nothing.
	report(api.VolumeBackupStatus{Status: "succeeded", FileID: "file-id", Bytes: 900, Archived: 3*mebibyte + 1})
	ns, _ = f.app.FindRecordById("namespaces", f.ns.Id)
	if got := before - ns.GetFloat("credits"); got != 4000 {
		t.Fatalf("charged twice: %v", got)
	}
}

func TestFailedExportPaysForWhatItArchived(t *testing.T) {
	f := newScheduleFixture(t)
	setExportPrice(t, f.app, 1000)
	f.ns.Set("credits", 0)
	f.ns.Set("monthly_allowance_credit", 3000)
	if err := f.app.Save(f.ns); err != nil {
		t.Fatal(err)
	}
	if err := chargeCredits(f.app, time.Now()); err != nil {
		t.Fatal(err)
	}
	_, _, b, snapshot := startExportFixture(t, f)
	if b == nil {
		t.Fatal("allowance alone should qualify the namespace for export")
	}
	if err := applyVolumeSnapshotStatuses(f.app, f.volume, []api.VolumeSnapshotStatus{{ID: snapshot.Id, Status: "ready", Backup: &api.VolumeBackupStatus{Status: "failed", Archived: 2 * mebibyte}}}); err != nil {
		t.Fatal(err)
	}
	b, _ = f.app.FindRecordById("volume_backups", b.Id)
	ns, _ := f.app.FindRecordById("namespaces", f.ns.Id)
	if b.GetString("status") != "failed" || ns.GetFloat("allowance_credit") != 1000 || ns.GetFloat("credits") != 0 {
		t.Fatalf("status %s, allowance %v, credits %v", b.GetString("status"), ns.GetFloat("allowance_credit"), ns.GetFloat("credits"))
	}
}

func TestExportNeedsPositiveBalance(t *testing.T) {
	f := newScheduleFixture(t)
	f.ns.Set("credits", 0)
	if err := f.app.Save(f.ns); err != nil {
		t.Fatal(err)
	}
	_, run, b, _ := startExportFixture(t, f)
	if b != nil || run.GetString("status") != "failed" || !strings.Contains(run.GetString("message"), "Not enough credits") {
		t.Fatalf("run = %s %q", run.GetString("status"), run.GetString("message"))
	}
}
