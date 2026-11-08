package platform

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
)

// Deleting a service deletes its records, but its repository datasets are on a runner that may
// not even be reachable. So every hour the backend compares what each runner reports holding
// with what it knows, and tells the runner to destroy what has had no service for a whole grace
// period. The same goes for a deleted namespace's roots, once they're empty. Volumes are never
// swept: they hold the only copy of someone's data.
const (
	// Set to false, globally, to stop the sweep, as when restoring an older database, which
	// wouldn't know about services created since. Nothing new is dropped while it's off.
	repoSweepKey = "repos.sweep_enabled"
	// Long enough to notice a restored database and turn the sweep off.
	repoSweepGrace = 24 * time.Hour
	// A runner's report older than this may not reflect what it holds.
	repoSweepFreshness = 5 * time.Minute
	// Per runner, per sweep: if something's wrong, it goes slowly enough to be stopped.
	repoSweepMaxDrops = 10
)

func repoSweepEnabled(app core.App) bool {
	rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", map[string]any{"k": repoSweepKey})
	if err != nil {
		return true
	}
	var enabled bool
	return json.Unmarshal([]byte(rec.GetString("value")), &enabled) != nil || enabled
}

func namespaceExists(app core.App, namespaceID string) (bool, error) {
	var n int
	err := app.DB().NewQuery(`SELECT COUNT(*) FROM namespaces WHERE id = {:id}`).
		Bind(map[string]any{"id": namespaceID}).Row(&n)
	return n > 0, err
}

// serviceExists reports whether a service exists in that namespace. A dataset under another
// namespace than its service's isn't that service's.
func serviceExists(app core.App, namespaceID, serviceID string) (bool, error) {
	var n int
	err := app.DB().NewQuery(`SELECT COUNT(*) FROM services WHERE id = {:id} AND namespace = {:ns}`).
		Bind(map[string]any{"id": serviceID, "ns": namespaceID}).Row(&n)
	return n > 0, err
}

func sweepRepoDatasets(app core.App, now time.Time) error {
	runners, err := app.FindAllRecords("runners")
	if err != nil {
		return err
	}
	enabled := repoSweepEnabled(app)
	for _, runner := range runners {
		if runner.GetString("status") != "ready" || now.Sub(runner.GetDateTime("last_heartbeat").Time()) > repoSweepFreshness {
			continue
		}
		if err := sweepRunner(app, runner.Id, now, enabled); err != nil {
			app.Logger().Error("sweeping a runner's repository datasets", "runner", runner.Id, "error", err)
		}
	}
	return nil
}

func sweepRunner(app core.App, runnerID string, now time.Time, enabled bool) error {
	return app.RunInTransaction(func(tx core.App) error {
		runner, err := tx.FindRecordById("runners", runnerID)
		if err != nil {
			return err
		}
		seen := map[string]time.Time{}
		if err := runner.UnmarshalJSONField("repo_orphans", &seen); err != nil {
			seen = map[string]time.Time{}
		}
		orphans := map[string]time.Time{}
		note := func(key string) {
			first, ok := seen[key]
			if !ok {
				first = now
			}
			orphans[key] = first
		}
		for ns, disk := range decodeRepoUsage(runner) {
			for _, service := range disk.Datasets {
				exists, err := serviceExists(tx, ns, service)
				if err != nil {
					return err
				}
				if !exists {
					note(ns + "/" + service)
				}
			}
			// A key with no slash is a namespace's roots. Its clock runs while its services'
			// datasets go, but it's only dropped once none are left.
			exists, err := namespaceExists(tx, ns)
			if err != nil {
				return err
			}
			if !exists {
				note(ns)
			}
		}
		var drops []string
		if enabled {
			usage := decodeRepoUsage(runner)
			for _, key := range slices.Sorted(maps.Keys(orphans)) {
				if !strings.Contains(key, "/") && len(usage[key].Datasets) > 0 {
					continue
				}
				if now.Sub(orphans[key]) >= repoSweepGrace && len(drops) < repoSweepMaxDrops {
					drops = append(drops, key)
				}
			}
		}
		var before []string
		if err := runner.UnmarshalJSONField("repo_drops", &before); err != nil {
			before = nil
		}
		if slices.Equal(before, drops) && maps.EqualFunc(seen, orphans, time.Time.Equal) {
			return nil
		}
		for _, key := range drops {
			if !slices.Contains(before, key) {
				tx.Logger().Info("dropping a leftover service dataset", "runner", runnerID, "dataset", key)
			}
		}
		runner.Set("repo_orphans", orphans)
		runner.Set("repo_drops", drops)
		return tx.Save(runner)
	})
}

// fillServiceDrops tells the runner which service datasets and namespace roots to destroy. Each is checked again
// here, so a service that has come back since the sweep, in a restored database, is safe.
func fillServiceDrops(tx core.App, s *api.WatchResponse, runner *core.Record) error {
	var drops []string
	if err := runner.UnmarshalJSONField("repo_drops", &drops); err != nil || !repoSweepEnabled(tx) {
		return nil
	}
	for _, key := range drops {
		ns, service, ok := strings.Cut(key, "/")
		if !ok {
			exists, err := namespaceExists(tx, ns)
			if err != nil {
				return err
			}
			if !exists {
				s.NamespaceDrops = append(s.NamespaceDrops, ns)
			}
			continue
		}
		exists, err := serviceExists(tx, ns, service)
		if err != nil {
			return err
		}
		if !exists {
			s.ServiceDrops = append(s.ServiceDrops, api.ServiceDrop{NamespaceID: ns, ServiceID: service})
		}
	}
	return nil
}
