package migrations

import (
	"fmt"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(uniqueNamesUp, uniqueNamesDown)
}

// uniqueName is a collection whose records are referred to by name within a parent.
type uniqueName struct {
	collection, parent, index string
}

var uniqueNames = []uniqueName{
	{"scheduled_jobs", "namespace", "idx_scheduled_jobs_namespace_name"},
	{"volume_snapshots", "volume", "idx_volume_snapshots_volume_name"},
	{"webhooks", "service", "idx_webhooks_service_name"},
	{"backup_connections", "namespace", "idx_backup_connections_namespace_name"},
}

// Scheduled jobs, snapshots, webhooks, and backup connections become unique by name within
// their parent, so abcli and the API can refer to them by name. Existing duplicates keep the
// oldest record's name; later ones get a numeric suffix (nightly, nightly-2).
func uniqueNamesUp(app core.App) error {
	for _, u := range uniqueNames {
		records, err := app.FindRecordsByFilter(u.collection, "name != ''", "created,id", 0, 0)
		if err != nil {
			return err
		}
		taken := map[string]bool{}
		for _, r := range records {
			taken[r.GetString(u.parent)+"\x00"+r.GetString("name")] = true
		}
		seen := map[string]bool{}
		for _, r := range records {
			key := r.GetString(u.parent) + "\x00" + r.GetString("name")
			if !seen[key] {
				seen[key] = true
				continue
			}
			for n := 2; ; n++ {
				name := fmt.Sprintf("%s-%d", r.GetString("name"), n)
				candidate := r.GetString(u.parent) + "\x00" + name
				if !taken[candidate] {
					taken[candidate] = true
					seen[candidate] = true
					if _, err := app.DB().Update(u.collection, dbx.Params{"name": name}, dbx.HashExp{"id": r.Id}).Execute(); err != nil {
						return err
					}
					break
				}
			}
		}
		c, err := app.FindCollectionByNameOrId(u.collection)
		if err != nil {
			return err
		}
		c.AddIndex(u.index, true, u.parent+", name", "name != ''")
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}

func uniqueNamesDown(app core.App) error {
	for _, u := range uniqueNames {
		c, err := app.FindCollectionByNameOrId(u.collection)
		if err != nil {
			return err
		}
		c.RemoveIndex(u.index)
		if err := app.Save(c); err != nil {
			return err
		}
	}
	return nil
}
