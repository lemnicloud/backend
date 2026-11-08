package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// The private network limit takes the same shape as the other namespace limits: the
// namespace field network_limit becomes limit_networks, and its platform default
// namespaces.network_limit becomes namespaces.limit_networks. Values carry over.
func init() {
	m.Register(limitNetworksUp, limitNetworksDown)
}

func limitNetworksUp(app core.App) error {
	return renameNetworkLimit(app, "network_limit", "limit_networks")
}

func limitNetworksDown(app core.App) error {
	return renameNetworkLimit(app, "limit_networks", "network_limit")
}

func renameNetworkLimit(app core.App, from, to string) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	if f := namespaces.Fields.GetByName(from); f != nil {
		f.SetName(to)
		if err := app.Save(namespaces); err != nil {
			return err
		}
	}
	defaults, err := app.FindAllRecords("platform_config", dbx.HashExp{"key": "namespaces." + from})
	if err != nil {
		return err
	}
	for _, r := range defaults {
		r.Set("key", "namespaces."+to)
		if err := app.Save(r); err != nil {
			return err
		}
	}
	return nil
}
