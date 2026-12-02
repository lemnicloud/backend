package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

const monthlyAllowanceKey = "namespaces.monthly_allowance_credit"

func init() {
	m.Register(func(app core.App) error {
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		namespaces.Fields.Add(
			&core.NumberField{Name: "allowance_credit", Min: types.Pointer(0.0)},
			&core.NumberField{Name: "monthly_allowance_credit", OnlyInt: true, Min: types.Pointer(-1.0)},
			&core.TextField{Name: "allowance_month", Hidden: true},
		)
		if err := app.Save(namespaces); err != nil {
			return err
		}
		config, err := app.FindCollectionByNameOrId("platform_config")
		if err != nil {
			return err
		}
		existing, err := app.CountRecords(config, dbx.HashExp{"key": monthlyAllowanceKey, "scope": "global"})
		if err != nil || existing > 0 {
			return err
		}
		record := core.NewRecord(config)
		record.Set("key", monthlyAllowanceKey)
		record.Set("scope", "global")
		record.Set("value", 0)
		return app.Save(record)
	}, func(app core.App) error {
		config, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": monthlyAllowanceKey})
		if err != nil {
			return err
		}
		for _, record := range config {
			if err := app.Delete(record); err != nil {
				return err
			}
		}
		namespaces, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		for _, field := range []string{"allowance_credit", "monthly_allowance_credit", "allowance_month"} {
			namespaces.Fields.RemoveByName(field)
		}
		return app.Save(namespaces)
	})
}
