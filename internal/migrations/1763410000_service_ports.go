package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

func init() {
	m.Register(func(app core.App) error {
		for _, name := range []string{"services", "releases"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			c.Fields.Add(&core.JSONField{Name: "additional_ports", MaxSize: 4096})
			if err := app.Save(c); err != nil {
				return err
			}
		}
		c, err := app.FindCollectionByNameOrId("service_routes")
		if err != nil {
			return err
		}
		c.Fields.Add(&core.NumberField{Name: "target_port", OnlyInt: true, Min: portsFloat(0), Max: portsFloat(9)})
		return app.Save(c)
	}, func(app core.App) error {
		// An older backend cannot resolve additional slots. Remove those routes rather
		// than silently turning them into primary-port routes when the field is dropped.
		if _, err := app.DB().NewQuery("DELETE FROM service_routes WHERE target_port != 0").Execute(); err != nil {
			return err
		}
		for _, name := range []string{"services", "releases", "service_routes"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if name == "service_routes" {
				c.Fields.RemoveByName("target_port")
			} else {
				c.Fields.RemoveByName("additional_ports")
			}
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	})
}

func portsFloat(v float64) *float64 { return &v }
