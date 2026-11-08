package migrations

import (
	"regexp"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Services are configured with environment variables, like on Heroku or Fly. They replace
// service_config (a JSON file in the jail), its reload policy, and the separate secrets
// collection: a secret is now an environment variable whose value can't be read back.
func init() {
	m.Register(envVarsUp, envVarsDown)
}

// EnvKey is the pattern for environment variable names.
const EnvKey = `^[A-Za-z_][A-Za-z0-9_]*$`

var EnvKeyRe = regexp.MustCompile(EnvKey)

func envVarsUp(app core.App) error {
	for _, name := range []string{"service_config", "secrets"} {
		if c, err := app.FindCollectionByNameOrId(name); err == nil {
			if err := app.Delete(c); err != nil {
				return err
			}
		}
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("reload_policy")
	// Bumped on every change to the service's variables; releases record which set they run.
	services.Fields.Add(&core.NumberField{Name: "env_version", OnlyInt: true})
	if err := app.Save(services); err != nil {
		return err
	}

	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.Add(
		&core.NumberField{Name: "env_version", OnlyInt: true},
		// Why the release exists: a code deploy, or a change to environment variables.
		&core.SelectField{Name: "reason", MaxSelect: 1, Values: []string{"deploy", "env"}},
	)
	if err := app.Save(releases); err != nil {
		return err
	}
	deployments, err := app.FindCollectionByNameOrId("deployments")
	if err != nil {
		return err
	}
	if f, ok := deployments.Fields.GetByName("kind").(*core.SelectField); ok {
		f.Values = []string{"deploy", "env_change", "upgrade", "tier_change"}
	}
	if err := app.Save(deployments); err != nil {
		return err
	}

	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	env := core.NewBaseCollection("env_vars")
	// Readable by the namespace; written only through PUT /api/services/{id}/env, which
	// replaces a service's whole set at once and makes one release out of it.
	env.ListRule = types.Pointer(readerRule)
	env.ViewRule = types.Pointer(readerRule)
	env.Fields.Add(
		&core.RelationField{Name: "service", CollectionId: services.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.TextField{Name: "key", Required: true, Max: 255, Pattern: EnvKey},
		&core.TextField{Name: "value", Max: 65536},
		&core.BoolField{Name: "secret"},
		// A secret's value lives here and is never returned by the API.
		&core.TextField{Name: "secret_value", Hidden: true, Max: 65536},
	)
	addTimestamps(env)
	env.AddIndex("idx_env_vars_service_key", true, "service, key", "")
	return app.Save(env)
}

func envVarsDown(app core.App) error {
	if c, err := app.FindCollectionByNameOrId("env_vars"); err == nil {
		if err := app.Delete(c); err != nil {
			return err
		}
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("env_version")
	services.Fields.Add(&core.SelectField{Name: "reload_policy", MaxSelect: 1, Values: []string{"signal", "http", "restart", "none"}})
	if err := app.Save(services); err != nil {
		return err
	}
	releases, err := app.FindCollectionByNameOrId("releases")
	if err != nil {
		return err
	}
	releases.Fields.RemoveByName("env_version")
	releases.Fields.RemoveByName("reason")
	return app.Save(releases)
}
