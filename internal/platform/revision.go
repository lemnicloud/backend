package platform

import (
	"fmt"
	"slices"
	"sync"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Collections whose changes affect what runners or edges should do.
// Every create, update or delete in them bumps the global revision.
var watchedCollections = []string{
	"backup_connections", "volume_backups",
	"platform_config", "runner_pools", "tiers", "runners", "edges", "runtimes", "runtime_versions",
	"secrets", "services", "env_vars", "releases", "cells", "networks", "volumes", "volume_snapshots",
}

// Fields that change constantly without changing desired state (heartbeats, status reports).
// An update that only touches these does not bump the revision.
var revisionIgnoredFields = map[string][]string{
	"runners": {"last_heartbeat", "applied_revision", "status", "repo_usage", "repo_orphans", "storage_revision", "storage_last_contact", "storage_session"},
	"edges":   {"applied_config", "last_contact", "last_error"},
	// What a runner reports about a cell. The edge reconciler separately watches the
	// routing fields among these, but runners don't get a new revision.
	"cells": {"actual_state", "ip", "ready_at", "restarts", "last_exit_reason"},
	// What a runner reports about a volume.
	"volumes":          {"status", "used_bytes", "last_error", "snapshot_used_bytes", "live_used_bytes", "logical_bytes"},
	"volume_snapshots": {"status", "last_error", "referenced_bytes", "unique_bytes"},
	// The console's icon for a service, fetched from its site.
	"services": {"favicon", "favicon_fetched_at", "ref_missing_since"},
}

func (p *Platform) bindRevision() {
	bump := func(e *core.RecordEvent) error {
		skip := !affectsRunners(e.Record)
		if err := e.Next(); err != nil {
			return err
		}
		if skip {
			return nil
		}
		return bumpRevision(e.App)
	}
	notify := func(e *core.RecordEvent) error {
		p.notifier.notify()
		return e.Next()
	}

	p.app.OnRecordCreateExecute(watchedCollections...).BindFunc(bump)
	p.app.OnRecordDeleteExecute(watchedCollections...).BindFunc(bump)
	p.app.OnRecordUpdateExecute(watchedCollections...).BindFunc(func(e *core.RecordEvent) error {
		if !changesDesiredState(e.Record) {
			return e.Next()
		}
		return bump(e)
	})

	p.app.OnRecordAfterCreateSuccess(watchedCollections...).BindFunc(notify)
	p.app.OnRecordAfterUpdateSuccess(watchedCollections...).BindFunc(notify)
	p.app.OnRecordAfterDeleteSuccess(watchedCollections...).BindFunc(notify)

	// namespaces is not watched as a whole: credits change on every charge. The repository
	// cap and the build limits are the fields runners apply, so only their changes wake them.
	p.app.OnRecordUpdateExecute("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if !runnerLimitsChanged(e.Record) {
			return e.Next()
		}
		if err := e.Next(); err != nil {
			return err
		}
		return bumpRevision(e.App)
	})
	p.app.OnRecordAfterUpdateSuccess("namespaces").BindFunc(func(e *core.RecordEvent) error {
		if runnerLimitsChanged(e.Record) {
			p.notifier.notify()
		}
		return e.Next()
	})
}

// runnerLimitsChanged reports whether a namespace update changes a limit runners apply.
func runnerLimitsChanged(ns *core.Record) bool {
	for _, f := range []string{"limit_repo_mb", "limit_build_seconds", "limit_build_mb"} {
		if ns.Original().GetInt(f) != ns.GetInt(f) {
			return true
		}
	}
	return false
}

// affectsRunners is false for platform_config keys runners never get, before and after the change.
func affectsRunners(r *core.Record) bool {
	if r.Collection().Name != "platform_config" {
		return true
	}
	return runnerConfigKey(r.GetString("key")) || (!r.IsNew() && runnerConfigKey(r.Original().GetString("key")))
}

// changesDesiredState reports whether an update touches anything besides ignored fields.
func changesDesiredState(r *core.Record) bool {
	ignored := revisionIgnoredFields[r.Collection().Name]
	// A networked cell's readiness changes its network's DNS answers, which runners serve.
	if r.Collection().Name == "cells" && r.GetString("network") != "" {
		ignored = slices.DeleteFunc(slices.Clone(ignored), func(f string) bool { return f == "actual_state" || f == "ready_at" })
	}
	orig := r.Original()
	for _, f := range r.Collection().Fields {
		name := f.GetName()
		if name == "updated" || slices.Contains(ignored, name) {
			continue
		}
		if fmt.Sprint(orig.Get(name)) != fmt.Sprint(r.Get(name)) {
			return true
		}
	}
	return false
}

func bumpRevision(app core.App) error {
	_, err := app.DB().NewQuery(`UPDATE angel_revision SET value = value + 1 WHERE id = 1`).Execute()
	return err
}

// CurrentRevision returns the global config revision.
func CurrentRevision(app core.App) (int64, error) {
	var rev int64
	err := app.DB().NewQuery(`SELECT value FROM angel_revision WHERE id = 1`).Row(&rev)
	return rev, err
}

// notifier wakes long-polling watchers after a committed change.
type notifier struct {
	mu sync.Mutex
	ch chan struct{}
}

func newNotifier() *notifier {
	return &notifier{ch: make(chan struct{})}
}

// wait returns a channel that is closed on the next notify.
func (n *notifier) wait() <-chan struct{} {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.ch
}

func (n *notifier) notify() {
	n.mu.Lock()
	defer n.mu.Unlock()
	close(n.ch)
	n.ch = make(chan struct{})
}
