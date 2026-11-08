package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// A domain can be a root domain, like example.com. A root can't hold a CNAME next to its other
// records, so it points at the service with the DNS provider's CNAME flattening (or an ALIAS or
// ANAME record), which answers with addresses and hides the CNAME. Ownership is then proved
// with TXT only. apex is set when the domain is added; a hostname never changes.
func init() {
	m.Register(func(app core.App) error {
		domains, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		domains.Fields.Add(&core.BoolField{Name: "apex"})
		return app.Save(domains)
	}, func(app core.App) error {
		domains, err := app.FindCollectionByNameOrId("domains")
		if err != nil {
			return err
		}
		if _, err := app.DB().NewQuery(`DELETE FROM domains WHERE apex = TRUE`).Execute(); err != nil {
			return err
		}
		domains.Fields.RemoveByName("apex")
		return app.Save(domains)
	})
}
