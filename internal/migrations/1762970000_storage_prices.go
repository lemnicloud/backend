package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// credits.per_mb_hour becomes one price for disk and one for S3. Both start at the old price,
// so nobody's charges change until an operator sets them apart. A price an operator has already
// set stays as it is.
func init() {
	m.Register(splitStoragePrice, joinStoragePrice)
}

func splitStoragePrice(app core.App) error {
	rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": "credits.per_mb_hour"})
	if err != nil {
		return err
	}
	for _, old := range rows {
		for _, key := range []string{"storage.disk_per_mb_hour", "storage.s3_per_mb_hour"} {
			set, err := app.CountRecords("platform_config", dbx.HashExp{"key": key, "scope": old.GetString("scope")})
			if err != nil {
				return err
			}
			if set > 0 {
				continue
			}
			r := core.NewRecord(old.Collection())
			r.Set("key", key)
			r.Set("scope", old.GetString("scope"))
			r.Set("value", old.GetString("value"))
			if err := app.Save(r); err != nil {
				return err
			}
		}
		if err := app.Delete(old); err != nil {
			return err
		}
	}
	return nil
}

func joinStoragePrice(app core.App) error {
	rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": "storage.disk_per_mb_hour"})
	if err != nil {
		return err
	}
	for _, disk := range rows {
		r := core.NewRecord(disk.Collection())
		r.Set("key", "credits.per_mb_hour")
		r.Set("scope", disk.GetString("scope"))
		r.Set("value", disk.GetString("value"))
		if err := app.Save(r); err != nil {
			return err
		}
	}
	for _, key := range []string{"storage.disk_per_mb_hour", "storage.s3_per_mb_hour"} {
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": key})
		if err != nil {
			return err
		}
		for _, r := range rows {
			if err := app.Delete(r); err != nil {
				return err
			}
		}
	}
	return nil
}
