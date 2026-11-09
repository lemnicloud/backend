package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Runtimes can share a FreeBSD base. A base is built from an empty dataset. A child
// clones that base and adds its own packages. service_user is the login for UID 1000.
// Empty means svc. Users cannot list or view a base.
func init() {
	m.Register(runtimeInheritanceUp, runtimeInheritanceDown)
}

func runtimeInheritanceUp(app core.App) error {
	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	runtimes.Fields.Add(
		&core.BoolField{Name: "base"},
		&core.RelationField{Name: "parent", CollectionId: runtimes.Id, MaxSelect: 1},
		&core.TextField{Name: "freebsd_release", Max: 16},
		&core.TextField{Name: "service_user", Max: 32},
	)
	if f, ok := runtimes.Fields.GetByName("base_packages").(*core.JSONField); ok {
		f.Required = false // a child may add nothing from FreeBSD-base
	}
	runtimes.ListRule = types.Pointer(usersOnly + ` && enabled = true && base = false`)
	runtimes.ViewRule = runtimes.ListRule
	if err := app.Save(runtimes); err != nil {
		return err
	}

	versions, err := app.FindCollectionByNameOrId("runtime_versions")
	if err != nil {
		return err
	}
	versions.Fields.Add(
		&core.RelationField{Name: "parent_version", CollectionId: versions.Id, MaxSelect: 1},
		&core.NumberField{Name: "total_bytes", OnlyInt: true, Min: types.Pointer(0.0)},
	)
	return app.Save(versions)
}

func runtimeInheritanceDown(app core.App) error {
	versions, err := app.FindCollectionByNameOrId("runtime_versions")
	if err != nil {
		return err
	}
	versions.Fields.RemoveByName("parent_version")
	versions.Fields.RemoveByName("total_bytes")
	if err := app.Save(versions); err != nil {
		return err
	}

	runtimes, err := app.FindCollectionByNameOrId("runtimes")
	if err != nil {
		return err
	}
	if f, ok := runtimes.Fields.GetByName("base_packages").(*core.JSONField); ok {
		f.Required = true
	}
	runtimes.Fields.RemoveByName("parent")
	runtimes.Fields.RemoveByName("base")
	runtimes.Fields.RemoveByName("freebsd_release")
	runtimes.Fields.RemoveByName("service_user")
	runtimes.ListRule = types.Pointer(usersOnly + ` && enabled = true`)
	runtimes.ViewRule = runtimes.ListRule
	return app.Save(runtimes)
}
