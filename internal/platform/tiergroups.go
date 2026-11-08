package platform

import (
	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// A runner pool has tier groups, and a tier group has tiers. Users pick a group, then one
// of its tiers; a tier runs on its group's pool.

func (p *Platform) bindTierGroups() {
	// Moving a group to another pool would move its tiers' services to other machines.
	p.app.OnRecordValidate("tier_groups").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		if !r.IsNew() && r.GetString("pool") != r.Original().GetString("pool") {
			if n, _ := e.App.CountRecords("tiers", dbx.HashExp{"group": r.Id}); n > 0 {
				return validation.Errors{"pool": validation.NewError("validation_pool", "This group has tiers. Move them to another group before changing its pool.")}
			}
		}
		return e.Next()
	})
}

// tierPool is the runner pool a tier runs on: its group's, or "" if the group is gone.
func tierPool(app core.App, tier *core.Record) string {
	group, err := app.FindRecordById("tier_groups", tier.GetString("group"))
	if err != nil {
		return ""
	}
	return group.GetString("pool")
}
