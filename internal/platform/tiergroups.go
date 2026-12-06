package platform

import (
	"encoding/json"
	"fmt"
	"regexp"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/internal/migrations"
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
	p.app.OnRecordValidate("tiers").BindFunc(func(e *core.RecordEvent) error {
		if err := validateTierEnvFields(e.Record); err != nil {
			return err
		}
		return e.Next()
	})
}

// tierRuntimeNameRe matches a runtime's name, which is the key in a tier's env maps.
var tierRuntimeNameRe = regexp.MustCompile(migrations.DNSLabel)

// validateTierEnvFields checks envs and build_envs. Each is an object of runtime
// names to objects of string values. A service receives only its own runtime's entry.
func validateTierEnvFields(r *core.Record) error {
	for _, field := range []string{"envs", "build_envs"} {
		if err := validateTierEnvField(r.GetString(field), field); err != nil {
			return err
		}
	}
	return nil
}

func validateTierEnvField(raw, field string) error {
	if raw == "" || raw == "null" {
		return nil
	}
	var all map[string]map[string]string
	if err := json.Unmarshal([]byte(raw), &all); err != nil {
		return validation.Errors{field: validation.NewError("validation_invalid", `Must be an object of runtime names to objects of string values, for example {"go": {"GOMEMLIMIT": "128MiB"}}.`)}
	}
	for name, vars := range all {
		if !tierRuntimeNameRe.MatchString(name) {
			return validation.Errors{field: validation.NewError("validation_invalid", name+" isn't a runtime name.")}
		}
		for key, value := range vars {
			if msg := checkEnvKey(key); msg != "" {
				return validation.Errors{field: validation.NewError("validation_invalid", msg)}
			}
			if len(value) > maxEnvValueBytes {
				return validation.Errors{field: validation.NewError("validation_invalid", fmt.Sprintf("%s can be up to %d KB.", key, maxEnvValueBytes>>10))}
			}
		}
	}
	return nil
}

// tierPool is the runner pool a tier runs on: its group's, or "" if the group is gone.
func tierPool(app core.App, tier *core.Record) string {
	group, err := app.FindRecordById("tier_groups", tier.GetString("group"))
	if err != nil {
		return ""
	}
	return group.GetString("pool")
}

// publicTier reports whether users may pick the tier: enabled and public. Non-public tiers
// are for operators until per-namespace grants exist.
func publicTier(app core.App, id string) bool {
	tier, err := app.FindRecordById("tiers", id)
	return err == nil && tier.GetBool("enabled") && tier.GetBool("public")
}

// publicPool reports whether users may place volumes in the pool: it's in an enabled region
// and has an enabled public tier.
func publicPool(app core.App, poolID string) bool {
	if poolID == "" {
		return false
	}
	if region := findRegion(app, poolRegionID(app, poolID)); region == nil || !region.GetBool("enabled") {
		return false
	}
	tiers, err := app.FindAllRecords("tiers", dbx.HashExp{"enabled": true, "public": true})
	if err != nil {
		return false
	}
	for _, tier := range tiers {
		if tierPool(app, tier) == poolID {
			return true
		}
	}
	return false
}
