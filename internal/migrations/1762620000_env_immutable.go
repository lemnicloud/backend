package migrations

import (
	"github.com/pocketbase/pocketbase/core"
	m "github.com/pocketbase/pocketbase/migrations"
)

// An immutable environment variable is set when the service is created and
// cannot be changed afterwards. The runtime's required_envs marks which ones.
func init() {
	m.Register(envImmutableUp, envImmutableDown)
}

func envImmutableUp(app core.App) error {
	env, err := app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		return err
	}
	env.Fields.Add(&core.BoolField{Name: "immutable"})
	return app.Save(env)
}

func envImmutableDown(app core.App) error {
	env, err := app.FindCollectionByNameOrId("env_vars")
	if err != nil {
		return err
	}
	env.Fields.RemoveByName("immutable")
	return app.Save(env)
}
