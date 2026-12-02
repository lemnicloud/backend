package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(onDemandTimeoutsUp, onDemandTimeoutsDown)
}

var onDemandTimeoutDefaults = map[string]int{
	"ondemand.idle_timeout_sec": 300,
	"ondemand.wake_timeout_sec": 60,
}

func onDemandTimeoutsUp(app core.App) error {
	config, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		return err
	}
	for key, value := range onDemandTimeoutDefaults {
		set, err := app.CountRecords("platform_config", dbx.HashExp{"key": key, "scope": "global"})
		if err != nil {
			return err
		}
		if set > 0 {
			continue
		}
		r := core.NewRecord(config)
		r.Set("key", key)
		r.Set("scope", "global")
		r.Set("value", value)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}

func onDemandTimeoutsDown(app core.App) error {
	for key := range onDemandTimeoutDefaults {
		rows, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": key, "scope": "global"})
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
