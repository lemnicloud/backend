package platform

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"time"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

var backupRemoteID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

type backupJobHandler struct{ p *Platform }
type backupJobConfig struct {
	Connection string `json:"connection"`
	KeepLast   int    `json:"keep_last"`
}

func backupSettings(job *core.Record) (backupJobConfig, error) {
	var c backupJobConfig
	if job.UnmarshalJSONField("config", &c) != nil || c.Connection == "" || c.KeepLast < 0 || c.KeepLast > 10000 {
		return c, apis.NewBadRequestError("Choose a backup connection and valid retention count.", nil)
	}
	return c, nil
}
func (h backupJobHandler) Validate(app core.App, job *core.Record) error {
	c, err := backupSettings(job)
	if err != nil {
		return err
	}
	connection, err := app.FindRecordById("backup_connections", c.Connection)
	if err != nil || connection.GetString("namespace") != job.GetString("namespace") {
		return apis.NewBadRequestError("Connect a storage destination in this namespace.", nil)
	}
	provider := backupProviders[connection.GetString("provider")]
	if provider == nil {
		return apis.NewBadRequestError("This backup destination is not supported.", nil)
	}
	if _, err = provider.Destination(app, connection); err != nil {
		return err
	}
	v, err := app.FindRecordById("volumes", job.GetString("target_id"))
	if err != nil || v.GetString("namespace") != job.GetString("namespace") {
		return apis.NewNotFoundError("Volume not found in this namespace.", nil)
	}
	return readyForSnapshot(v)
}
func (h backupJobHandler) Start(app core.App, job, run *core.Record, now time.Time) (string, error) {
	v, err := app.FindRecordById("volumes", job.GetString("target_id"))
	if err != nil {
		return "", err
	}
	if !h.p.runnerCan(v.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_BACKUPS_ZSTD) {
		return "", apis.NewApiError(503, "This volume's runner must be upgraded to support Zstandard exports.", nil)
	}
	config, err := backupSettings(job)
	if err != nil {
		return "", err
	}
	if err = checkExportCredits(app, job.GetString("namespace")); err != nil {
		return "", err
	}
	connection, err := app.FindRecordById("backup_connections", config.Connection)
	if err != nil || connection.GetString("namespace") != job.GetString("namespace") {
		return "", apis.NewBadRequestError("Backup connection is unavailable.", nil)
	}
	actor, err := scheduledPrincipal(app, job)
	if err != nil {
		return "", apis.NewForbiddenError("The schedule’s execution account or API key is unavailable.", nil)
	}
	s, err := h.p.queueVolumeSnapshot(app, v.Id, actor, "Backup · "+now.UTC().Format(time.RFC3339), job.Id, run.Id, now)
	if err != nil {
		return "", err
	}
	s.Set("temporary", true)
	if err = app.Save(s); err != nil {
		return "", err
	}
	c, err := app.FindCollectionByNameOrId("volume_backups")
	if err != nil {
		return "", err
	}
	b := core.NewRecord(c)
	b.Set("namespace", job.GetString("namespace"))
	b.Set("volume", v.Id)
	b.Set("snapshot", s.Id)
	b.Set("connection", config.Connection)
	b.Set("provider", connection.GetString("provider"))
	b.Set("schedule_id", job.Id)
	b.Set("scheduled_run", run.Id)
	b.Set("filename", fmt.Sprintf("%s-%s-%s.tar.zst", v.GetString("name"), now.UTC().Format("20060102T150405Z"), s.Id))
	b.Set("keep_last", config.KeepLast)
	b.Set("status", "pending")
	if err = app.Save(b); err != nil {
		return "", err
	}
	return b.Id, nil
}
func (h backupJobHandler) Poll(app core.App, run *core.Record) (jobProgress, error) {
	b, err := app.FindRecordById("volume_backups", run.GetString("result_id"))
	if err != nil {
		return jobProgress{Status: "failed", Message: "Backup state is unavailable."}, nil
	}
	if b.GetString("namespace") != run.GetString("namespace") || b.GetString("scheduled_run") != run.Id {
		return jobProgress{}, errors.New("backup does not belong to this run")
	}
	status := b.GetString("status")
	if status != "succeeded" && status != "failed" {
		status = "running"
	}
	return jobProgress{Status: status, Message: b.GetString("last_error")}, nil
}

// Requests are attached to native snapshots so existing runner ownership and
// deletion protections also cover exports. Credentials are never stored in runs.
func backupForSnapshot(app core.App, s *core.Record) (*api.VolumeBackup, error) {
	if !s.GetBool("temporary") {
		return nil, nil
	}
	rows, err := app.FindAllRecords("volume_backups", dbx.HashExp{"snapshot": s.Id, "status": []any{"pending", "running"}})
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	b := rows[0]
	c, err := app.FindRecordById("backup_connections", b.GetString("connection"))
	if err != nil || c.GetString("namespace") != s.GetString("namespace") {
		return &api.VolumeBackup{ID: b.Id}, nil
	}
	provider := backupProviders[c.GetString("provider")]
	if provider == nil {
		return &api.VolumeBackup{ID: b.Id}, nil
	}
	destination, err := provider.Destination(app, c)
	if err != nil {
		return &api.VolumeBackup{ID: b.Id}, nil
	}
	return &api.VolumeBackup{ID: b.Id, ScheduleID: b.GetString("schedule_id"), Filename: b.GetString("filename"), KeepLast: b.GetInt("keep_last"), Destination: destination}, nil
}
func applyBackupStatus(app core.App, s *core.Record, result *api.VolumeBackupStatus) error {
	if result == nil {
		return nil
	}
	b, err := app.FindFirstRecordByData("volume_backups", "snapshot", s.Id)
	if err != nil {
		return err
	}
	if b.GetString("namespace") != s.GetString("namespace") || b.GetString("volume") != s.GetString("volume") {
		return apis.NewBadRequestError("Backup ownership does not match this snapshot.", nil)
	}
	if b.GetString("status") == "succeeded" || b.GetString("status") == "failed" {
		return nil
	}
	if result.Status != "running" && result.Status != "succeeded" && result.Status != "failed" || result.Bytes < 0 || result.Archived < 0 {
		return apis.NewBadRequestError("Invalid backup result.", nil)
	}
	// A report states one attempt's total, and a restart starts over from 0, so the most
	// any report said is what the run archived. Duplicates and restarts can't add twice.
	if result.Archived > int64(b.GetInt("archived_bytes")) {
		b.Set("archived_bytes", result.Archived)
	}
	if result.Status == "succeeded" && !backupRemoteID.MatchString(result.FileID) {
		return apis.NewBadRequestError("Invalid backup file identifier.", nil)
	}
	b.Set("status", result.Status)
	b.Set("bytes", result.Bytes)
	b.Set("file_id", result.FileID)
	// Never accept arbitrary runner/provider error text into user-visible history.
	message := ""
	if result.Status == "failed" {
		message = "Backup failed. Check the storage connection and available space, then run the schedule again."
	} else if result.Error != "" {
		message = "Backup completed, but remote retention could not finish."
	}
	b.Set("last_error", message)
	if result.Status != "running" {
		if err = chargeExport(app, b); err != nil {
			return err
		}
	}
	if err = app.Save(b); err != nil {
		return err
	}
	if result.Status != "running" {
		return queueVolumeSnapshotDeletion(app, s)
	}
	return nil
}

// checkExportCredits refuses a new export unless the balance is above zero, as for a new
// volume. A system namespace is not checked.
func checkExportCredits(app core.App, namespaceID string) error {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return err
	}
	if ns.GetString("kind") == "system" || availableCredits(ns) > 0 {
		return nil
	}
	return apis.NewApiError(http.StatusPaymentRequired, "Not enough credits to run this export.", nil)
}

// chargeExport subtracts a finished export's cost from its namespace, once. The cost is its
// archived file data at the current price, rounded up to the next MB. A failed run pays for
// what it archived. The caller saves b in the same transaction.
func chargeExport(app core.App, b *core.Record) error {
	if b.GetBool("charged") {
		return nil
	}
	b.Set("charged", true)
	ns, err := app.FindRecordById("namespaces", b.GetString("namespace"))
	if err != nil {
		return err
	}
	if ns.GetString("kind") == "system" {
		return nil
	}
	cost := exportRunCredits(int64(b.GetInt("archived_bytes")), ExportPrice(app))
	if cost <= 0 {
		return nil
	}
	debitNamespaceCredits(app, ns, cost, time.Now())
	return app.Save(ns)
}
