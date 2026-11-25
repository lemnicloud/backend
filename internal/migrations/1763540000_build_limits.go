package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// limit_build_seconds is the longest one build may run and limit_build_mb is the quota of
// a build's writable clone. They take the same shape as the other namespace limits: 0 uses
// the platform default (namespaces.limit_build_* in platform_config), -1 allows none, and
// anything above 0 is the namespace's own limit. Operators only. The defaults are added
// here unless an operator has already set them.
func init() {
	m.Register(buildLimitsUp, buildLimitsDown)
}

var buildLimitDefaults = map[string]int{
	"namespaces.limit_build_seconds": 300,
	"namespaces.limit_build_mb":      1024,
}

func buildLimitsUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	for _, name := range []string{"limit_build_seconds", "limit_build_mb"} {
		if namespaces.Fields.GetByName(name) == nil {
			namespaces.Fields.Add(&core.NumberField{Name: name, OnlyInt: true, Min: types.Pointer(-1.0)})
		}
	}
	if err := app.Save(namespaces); err != nil {
		return err
	}
	config, err := app.FindCollectionByNameOrId("platform_config")
	if err != nil {
		return err
	}
	for key, value := range buildLimitDefaults {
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

func buildLimitsDown(app core.App) error {
	for key := range buildLimitDefaults {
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
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("limit_build_seconds")
	namespaces.Fields.RemoveByName("limit_build_mb")
	return app.Save(namespaces)
}
