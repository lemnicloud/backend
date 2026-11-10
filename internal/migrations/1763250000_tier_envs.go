package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Variables a tier sets for one runtime. envs reach the running service.
// build_envs reach the build jail. The key is the runtime's name, so a go
// entry is not given to bun.
func init() {
	m.Register(tierEnvsUp, tierEnvsDown)
}

func tierEnvsUp(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.Add(&core.JSONField{
		Name: "envs",
		Help: `Variables for a running service, by runtime name. Example: {"go": {"GOMEMLIMIT": "128MiB", "GOGC": "20"}}. Only that runtime receives them.`,
	})
	tiers.Fields.Add(&core.JSONField{
		Name: "build_envs",
		Help: `Variables for a build, by runtime name. Example: {"go": {"GOFLAGS": "-p=1"}}. Only that runtime's build receives them.`,
	})
	return app.Save(tiers)
}

func tierEnvsDown(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	tiers.Fields.RemoveByName("build_envs")
	tiers.Fields.RemoveByName("envs")
	return app.Save(tiers)
}
