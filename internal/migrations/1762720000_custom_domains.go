package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

func init() {
	m.Register(func(app core.App) error {
		ns, err := app.FindCollectionByNameOrId("namespaces")
		if err != nil {
			return err
		}
		svc, err := app.FindCollectionByNameOrId("services")
		if err != nil {
			return err
		}
		c := core.NewBaseCollection("domains")
		c.ListRule = types.Pointer(usersOnly + " && " + readerRule)
		c.ViewRule = c.ListRule
		// All mutations go through authorized endpoints; users cannot assert verification.
		c.Fields.Add(
			&core.RelationField{Name: "namespace", CollectionId: ns.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.RelationField{Name: "service", CollectionId: svc.Id, Required: true, MaxSelect: 1, CascadeDelete: true},
			&core.TextField{Name: "hostname", Required: true, Max: 253},
			&core.TextField{Name: "verified_target", Max: 253},
			&core.SelectField{Name: "status", Required: true, MaxSelect: 1, Values: []string{"pending", "configuring", "ready", "attention"}},
			&core.DateField{Name: "expires_at"}, &core.DateField{Name: "verified_at"}, &core.DateField{Name: "last_checked_at"},
			&core.DateField{Name: "dns_failed_since"}, &core.DateField{Name: "https_checked_at"},
			&core.TextField{Name: "last_error"},
		)
		addTimestamps(c)
		c.AddIndex("idx_domains_hostname", true, "hostname", "")
		if err := app.Save(c); err != nil {
			return err
		}
		// Deliberately not relations: tombstones survive service/namespace deletion.
		claims := core.NewBaseCollection("domain_targets")
		claims.Fields.Add(&core.TextField{Name: "hostname", Required: true}, &core.TextField{Name: "service_id", Required: true})
		claims.AddIndex("idx_domain_targets_hostname", true, "hostname", "")
		return app.Save(claims)
	}, func(app core.App) error {
		for _, name := range []string{"domains", "domain_targets"} {
			c, err := app.FindCollectionByNameOrId(name)
			if err != nil {
				return err
			}
			if err := app.Delete(c); err != nil {
				return err
			}
		}
		return nil
	})
}
