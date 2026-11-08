package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Network caps per cell, in Mbit/s. net_up_mbps is what the cell sends (uploads, and
// responses served through the load balancer); net_down_mbps is what it receives
// (downloads, and requests from the load balancer). Private networks aren't capped.
// Empty means no limit.
func init() {
	m.Register(tierNetworkUp, tierNetworkDown)
}

var tierNetworkFields = []string{"net_up_mbps", "net_down_mbps"}

func tierNetworkUp(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	for _, f := range tierNetworkFields {
		tiers.Fields.Add(&core.NumberField{Name: f, OnlyInt: true, Min: types.Pointer(1.0)})
	}
	return app.Save(tiers)
}

func tierNetworkDown(app core.App) error {
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	for _, f := range tierNetworkFields {
		tiers.Fields.RemoveByName(f)
	}
	return app.Save(tiers)
}
