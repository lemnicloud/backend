package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Networks: private networks a namespace's services can join. A network is one RFC 1918
// range; a service joins at most one, and each of its cells gets an address in it.
func init() {
	m.Register(networksUp, networksDown)
}

func networksUp(app core.App) error {
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	networks := core.NewBaseCollection("networks")
	tenantRules(networks, true)
	networks.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.TextField{Name: "ip_range", Required: true, Max: 18},
		// The VXLAN network identifier, assigned by the backend.
		&core.NumberField{Name: "vxlan_id", OnlyInt: true, Hidden: true},
	)
	addTimestamps(networks)
	networks.AddIndex("idx_networks_namespace_name", true, "namespace, name", "")
	networks.AddIndex("idx_networks_vxlan_id", true, "vxlan_id", "")
	if err := app.Save(networks); err != nil {
		return err
	}

	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.Add(&core.RelationField{Name: "network", CollectionId: networks.Id, MaxSelect: 1})
	if err := app.Save(services); err != nil {
		return err
	}

	cells, err := app.FindCollectionByNameOrId("cells")
	if err != nil {
		return err
	}
	cells.Fields.Add(
		&core.RelationField{Name: "network", CollectionId: networks.Id, MaxSelect: 1},
		&core.TextField{Name: "network_address", Max: 15},
	)
	// Two cells never share an address in a network, even under concurrent rollouts.
	cells.AddIndex("idx_cells_network_address", true, "network, network_address", "network_address != ''")
	return app.Save(cells)
}

func networksDown(app core.App) error {
	cells, err := app.FindCollectionByNameOrId("cells")
	if err != nil {
		return err
	}
	cells.RemoveIndex("idx_cells_network_address")
	cells.Fields.RemoveByName("network")
	cells.Fields.RemoveByName("network_address")
	if err := app.Save(cells); err != nil {
		return err
	}
	services, err := app.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	services.Fields.RemoveByName("network")
	if err := app.Save(services); err != nil {
		return err
	}
	networks, err := app.FindCollectionByNameOrId("networks")
	if err != nil {
		return err
	}
	return app.Delete(networks)
}
