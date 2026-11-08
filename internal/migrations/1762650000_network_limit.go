package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// network_limit is how many private networks a namespace may have. 0 uses the
// platform default (namespaces.network_limit in platform_config), -1 allows none,
// and anything above 0 is the namespace's own limit. Operators only.
func init() {
	m.Register(networkLimitUp, networkLimitDown)
}

func networkLimitUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.NumberField{Name: "network_limit", OnlyInt: true, Min: types.Pointer(-1.0)})
	return app.Save(namespaces)
}

func networkLimitDown(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("network_limit")
	return app.Save(namespaces)
}
