package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		configs, err := app.FindCollectionByNameOrId("edge_configs")
		if err != nil {
			return err
		}
		configs.Fields.Add(&core.SelectField{Name: "kind", MaxSelect: 1, Values: []string{"legacy", "crowdsec_ip", "appsec"}})
		if err := app.Save(configs); err != nil {
			return err
		}
		edges, err := app.FindCollectionByNameOrId("edges")
		if err != nil {
			return err
		}
		edges.Fields.Add(&core.JSONField{Name: "traffic_capabilities"})
		if err := app.Save(edges); err != nil {
			return err
		}
		for _, profile := range []struct{ name, kind, description, icon string }{
			{"CrowdSec IP protection", "crowdsec_ip", "Block IP addresses and networks banned by CrowdSec.", "shield-check"},
			{"CrowdSec AppSec", "appsec", "Inspect service requests with CrowdSec AppSec. Bodies over 64 KiB or without a known size are rejected.", "shield"},
		} {
			name := profile.name
			if _, err := app.FindFirstRecordByData("edge_configs", "name", name); err == nil {
				name += " (native)"
			}
			if _, err := app.FindFirstRecordByData("edge_configs", "name", name); err == nil {
				continue
			}
			r := core.NewRecord(configs)
			r.Set("name", name)
			r.Set("kind", profile.kind)
			r.Set("description", profile.description)
			r.Set("icon", profile.icon)
			r.Set("config", map[string]any{"failure_action": "allow"})
			if err := app.Save(r); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		for collection, field := range map[string]string{"edge_configs": "kind", "edges": "traffic_capabilities"} {
			c, err := app.FindCollectionByNameOrId(collection)
			if err != nil {
				return err
			}
			c.Fields.RemoveByName(field)
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	})
}
