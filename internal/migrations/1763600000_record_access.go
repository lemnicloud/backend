package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func init() {
	m.Register(func(app core.App) error { return setRecordAccess(app, true) },
		func(app core.App) error { return setRecordAccess(app, false) })
}

func setRecordAccess(app core.App, restricted bool) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	users, err := app.FindCollectionByNameOrId("users")
	if err != nil {
		return err
	}
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	if restricted {
		namespaces.Fields.RemoveByName("display_name")
		users.DeleteRule = nil
		runtimes.ListRule, runtimes.ViewRule = nil, nil
	} else {
		namespaces.Fields.Add(&core.TextField{Name: "display_name", Max: 255})
		users.DeleteRule = types.Pointer(`id = @request.auth.id`)
		runtimes.ListRule = types.Pointer(usersOnly + ` && enabled = true && base = false`)
		runtimes.ViewRule = runtimes.ListRule
	}
	// Hidden fields also stay out of tenant-facing relation filters.
	for _, name := range []string{"base_packages", "packages", "files", "setup_commands", "envs", "smoke_tests", "pools", "definition_hash", "base", "parent", "freebsd_release", "service_user", "rpc", "shell"} {
		runtimes.Fields.GetByName(name).SetHidden(restricted)
	}
	for _, name := range []string{"envs", "build_envs"} {
		tiers.Fields.GetByName(name).SetHidden(restricted)
	}
	for _, collection := range []*core.Collection{namespaces, users, runtimes, tiers} {
		if err := app.Save(collection); err != nil {
			return err
		}
	}
	return nil
}
