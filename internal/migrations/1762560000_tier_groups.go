package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Tier groups: a runner pool has tier groups, and a tier group has tiers. A group is what
// users pick before a tier: a display name, description and order (say, general-purpose
// and storage-dedicated tiers on the same machines). A tier no longer names a pool; it
// runs on its group's. Runner pools lose their display name, description and order: they
// are infrastructure only. Signed-in users can read tier groups, as they can tiers.
//
// Existing tiers move into one group per pool, carrying the pool's presentation fields.
func init() {
	m.Register(tierGroupsUp, tierGroupsDown)
}

var poolPresentationFields = []string{"display_name", "description", "sort_order"}

func tierGroupsUp(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}

	groups := core.NewBaseCollection("tier_groups")
	groups.ListRule = types.Pointer(usersOnly)
	groups.ViewRule = groups.ListRule
	groups.Fields.Add(
		&core.TextField{Name: "name", Required: true, Max: 63, Pattern: DNSLabel},
		&core.TextField{Name: "display_name", Max: 64},
		&core.TextField{Name: "description", Max: 280},
		&core.RelationField{Name: "pool", CollectionId: pools.Id, Required: true, MaxSelect: 1},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
	)
	addTimestamps(groups)
	groups.AddIndex("idx_tier_groups_name", true, "name", "")
	if err := app.Save(groups); err != nil {
		return err
	}

	tiers.Fields.Add(&core.RelationField{Name: "group", CollectionId: groups.Id, MaxSelect: 1})
	if err := app.Save(tiers); err != nil {
		return err
	}

	poolRecords, err := app.FindAllRecords(pools)
	if err != nil {
		return err
	}
	for _, p := range poolRecords {
		members, err := app.FindAllRecords(tiers, dbx.HashExp{"pool": p.Id})
		if err != nil {
			return err
		}
		if len(members) == 0 {
			continue
		}
		g := core.NewRecord(groups)
		g.Set("name", p.GetString("name"))
		g.Set("display_name", p.GetString("display_name"))
		g.Set("description", p.GetString("description"))
		g.Set("pool", p.Id)
		g.Set("sort_order", p.GetInt("sort_order"))
		if err := app.Save(g); err != nil {
			return err
		}
		for _, t := range members {
			t.Set("group", g.Id)
			if err := app.SaveNoValidate(t); err != nil {
				return err
			}
		}
	}

	if group, ok := tiers.Fields.GetByName("group").(*core.RelationField); ok {
		group.Required = true
	}
	tiers.Fields.RemoveByName("pool")
	if err := app.Save(tiers); err != nil {
		return err
	}
	for _, f := range poolPresentationFields {
		pools.Fields.RemoveByName(f)
	}
	return app.Save(pools)
}

func tierGroupsDown(app core.App) error {
	pools, err := app.FindCollectionByNameOrId("runner_pools")
	if err != nil {
		return err
	}
	tiers, err := app.FindCollectionByNameOrId("tiers")
	if err != nil {
		return err
	}
	groups, err := app.FindCollectionByNameOrId("tier_groups")
	if err != nil {
		return err
	}
	pools.Fields.Add(
		&core.TextField{Name: "display_name", Max: 64},
		&core.TextField{Name: "description", Max: 280},
		&core.NumberField{Name: "sort_order", OnlyInt: true},
	)
	if err := app.Save(pools); err != nil {
		return err
	}
	// Each pool takes the presentation of its first group.
	rows, err := app.FindAllRecords(groups)
	if err != nil {
		return err
	}
	done := map[string]bool{}
	for _, g := range rows {
		id := g.GetString("pool")
		if done[id] {
			continue
		}
		done[id] = true
		p, err := app.FindRecordById(pools, id)
		if err != nil {
			continue
		}
		p.Set("display_name", g.GetString("display_name"))
		p.Set("description", g.GetString("description"))
		p.Set("sort_order", g.GetInt("sort_order"))
		if err := app.SaveNoValidate(p); err != nil {
			return err
		}
	}
	tiers.Fields.Add(&core.RelationField{Name: "pool", CollectionId: pools.Id, MaxSelect: 1})
	if err := app.Save(tiers); err != nil {
		return err
	}
	tierRows, err := app.FindAllRecords(tiers)
	if err != nil {
		return err
	}
	for _, t := range tierRows {
		if g, err := app.FindRecordById(groups, t.GetString("group")); err == nil {
			t.Set("pool", g.GetString("pool"))
			if err := app.SaveNoValidate(t); err != nil {
				return err
			}
		}
	}
	tiers.Fields.RemoveByName("group")
	if pool, ok := tiers.Fields.GetByName("pool").(*core.RelationField); ok {
		pool.Required = true
	}
	if err := app.Save(tiers); err != nil {
		return err
	}
	return app.Delete(groups)
}
