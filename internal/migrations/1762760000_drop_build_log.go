package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Build output lives in VictoriaLogs. The columns only held a tail or a one-line reason.
func init() {
	m.Register(func(app core.App) error {
		for _, name := range []string{"releases", "runtime_versions"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			c.Fields.RemoveByName("build_log")
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	}, func(app core.App) error {
		for _, name := range []string{"releases", "runtime_versions"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			c.Fields.Add(&core.TextField{Name: "build_log", Max: 65536})
			if err := app.Save(c); err != nil {
				return err
			}
		}
		return nil
	})
}
