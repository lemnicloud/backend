package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A variable is used at run, as every existing one is, or only at build.
func init() {
	m.Register(func(app core.App) error {
		env, err := app.FindCollectionByNameOrId("env_vars")
		if err != nil {
			return err
		}
		env.Fields.Add(&core.SelectField{Name: "stage", MaxSelect: 1, Values: []string{"run", "build"}})
		if err := app.Save(env); err != nil {
			return err
		}
		_, err = app.DB().Update("env_vars", dbx.Params{"stage": "run"}, dbx.NewExp("1=1")).Execute()
		return err
	}, func(app core.App) error {
		env, err := app.FindCollectionByNameOrId("env_vars")
		if err != nil {
			return err
		}
		env.Fields.RemoveByName("stage")
		return app.Save(env)
	})
}
