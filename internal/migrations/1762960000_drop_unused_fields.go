package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Fields nothing reads, and the cron service type, which nothing ever scheduled. A cron service
// was a worker in all but name: its process ran continuously.
var unusedFields = map[string][]string{
	"edges":        {"server_cert_fingerprint", "client_key_ref", "private_address"},
	"runner_pools": {"labels"},
	"runners":      {"labels"},
	"runtimes":     {"audit_policy"},
	"services":     {"autostart", "health_path", "cron_schedule"},
}

func init() {
	m.Register(func(app core.App) error {
		if _, err := app.DB().NewQuery(`UPDATE services SET type = 'worker' WHERE type = 'cron'`).Execute(); err != nil {
			return err
		}
		for name, fields := range unusedFields {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			for _, f := range fields {
				c.Fields.RemoveByName(f)
			}
			if name == "services" {
				if f, ok := c.Fields.GetByName("type").(*core.SelectField); ok {
					f.Values = []string{"web", "private", "worker"}
				}
			}
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		add := func(name string, fields ...core.Field) error {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			c.Fields.Add(fields...)
			if name == "services" {
				if f, ok := c.Fields.GetByName("type").(*core.SelectField); ok {
					f.Values = []string{"web", "private", "worker", "cron"}
				}
			}
			return app.Save(c)
		}
		if err := add("edges", &core.TextField{Name: "server_cert_fingerprint"}, &core.TextField{Name: "client_key_ref", Hidden: true}, &core.TextField{Name: "private_address"}); err != nil {
			return err
		}
		if err := add("runner_pools", &core.JSONField{Name: "labels"}); err != nil {
			return err
		}
		if err := add("runners", &core.JSONField{Name: "labels"}); err != nil {
			return err
		}
		if err := add("runtimes", &core.SelectField{Name: "audit_policy", MaxSelect: 1, Values: []string{"warn", "fail"}}); err != nil {
			return err
		}
		return add("services", &core.BoolField{Name: "autostart"}, &core.TextField{Name: "health_path"}, &core.TextField{Name: "cron_schedule"})
	})
}
