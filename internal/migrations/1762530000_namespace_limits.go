package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Namespace limits as form fields, replacing the unused quota JSON: limit_cpu,
// limit_memory_mb and limit_storage_mb. 0 means the platform default (namespaces.limit_* in platform_config),
// -1 means none allowed, and anything above 0 is the namespace's own limit. Operators only.
func init() {
	m.Register(namespaceLimitsUp, namespaceLimitsDown)
}

func namespaceLimitsUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("quota")
	namespaces.Fields.Add(
		&core.NumberField{Name: "limit_cpu", Min: types.Pointer(-1.0)},
		&core.NumberField{Name: "limit_memory_mb", OnlyInt: true, Min: types.Pointer(-1.0)},
		&core.NumberField{Name: "limit_storage_mb", OnlyInt: true, Min: types.Pointer(-1.0)},
	)
	return app.Save(namespaces)
}

func namespaceLimitsDown(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	for _, f := range []string{"limit_cpu", "limit_memory_mb", "limit_storage_mb"} {
		namespaces.Fields.RemoveByName(f)
	}
	namespaces.Fields.Add(&core.JSONField{Name: "quota"})
	return app.Save(namespaces)
}
