package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Regions: where services run. A region has runner pools, edges and networks, and its own
// service and S3 domains, which replace the global services.domain and storage.domain
// settings. Operators create regions; users read them through /api/platform/regions, so the
// collection has no user rules.
//
// Tier and tier group names become unique per region, not platform-wide, so each region can
// have its own x1: the backend checks them, since a unique index can't span the relation.
//
// Existing pools, edges and networks have no region until an operator sets one; pools without
// one aren't offered to users, and an edge without one gets nothing to serve.
func init() {
	m.Register(regionsUp, regionsDown)
}

// HostnamePattern is a lowercase DNS name of two or more labels, such as in.angelbase.ai.id.
const HostnamePattern = `^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`

var regionMembers = []string{"runner_pools", "edges", "networks"}

func regionsUp(app core.App) error {
	regions := core.NewBaseCollection("regions")
	regions.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.TextField{Name: "display_name", Required: true, Max: 64},
		&core.TextField{Name: "country", Required: true, Min: 2, Max: 2, Pattern: `^[A-Z]{2}$`},
		&core.TextField{Name: "services_domain", Required: true, Max: 253, Pattern: HostnamePattern},
		&core.TextField{Name: "s3_domain", Max: 253, Pattern: HostnamePattern},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
		&core.BoolField{Name: "enabled"},
	)
	addTimestamps(regions)
	regions.AddIndex("idx_regions_name", true, "name", "")
	regions.AddIndex("idx_regions_services_domain", true, "services_domain", "")
	regions.AddIndex("idx_regions_s3_domain", true, "s3_domain", "s3_domain != ''")
	if err := app.Save(regions); err != nil {
		return err
	}
	for _, name := range regionMembers {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return err
		}
		c.Fields.Add(&core.RelationField{Name: "region", CollectionId: regions.Id, Required: true, MaxSelect: 1})
		c.AddIndex("idx_"+name+"_region", false, "region", "")
		if err := app.Save(c); err != nil {
			return err
		}
	}
	// The backend probes services through their region's edge, at this address.
	edges, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		return err
	}
	edges.Fields.Add(&core.TextField{Name: "private_address", Max: 253})
	if err := app.Save(edges); err != nil {
		return err
	}
	for _, c := range []struct{ collection, index string }{{"tiers", "idx_tiers_name"}, {"tier_groups", "idx_tier_groups_name"}} {
		col, err := app.FindCollectionByNameOrId(c.collection)
		if err != nil {
			return err
		}
		col.RemoveIndex(c.index)
		col.AddIndex(c.index, false, "name", "")
		if err := app.Save(col); err != nil {
			return err
		}
	}
	// The global domains are now each region's.
	_, err = app.DB().Delete("platform_config", dbx.And(dbx.HashExp{"scope": "global"}, dbx.In("key", "services.domain", "storage.domain"))).Execute()
	return err
}

func regionsDown(app core.App) error {
	for _, c := range []struct{ collection, index string }{{"tiers", "idx_tiers_name"}, {"tier_groups", "idx_tier_groups_name"}} {
		col, err := app.FindCollectionByNameOrId(c.collection)
		if err != nil {
			return err
		}
		col.RemoveIndex(c.index)
		col.AddIndex(c.index, true, "name", "")
		if err := app.Save(col); err != nil {
			return err
		}
	}
	if edges, err := app.FindCollectionByNameOrId("edges"); err == nil {
		edges.Fields.RemoveByName("private_address")
		if err := app.Save(edges); err != nil {
			return err
		}
	}
	for _, name := range regionMembers {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			return err
		}
		c.RemoveIndex("idx_" + name + "_region")
		c.Fields.RemoveByName("region")
		if err := app.Save(c); err != nil {
			return err
		}
	}
	regions, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		return err
	}
	return app.Delete(regions)
}
