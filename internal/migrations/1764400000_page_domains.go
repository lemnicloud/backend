package migrations

import (
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
)

// Page domains: a custom domain belongs to a service or a page, never both. The service
// relation becomes optional and a page relation sits beside it, and domain_targets gains
// page_id beside service_id. Exactly one owner is enforced by a validate hook in the
// platform package, so every backend write path is covered.
func init() {
	m.Register(pageDomainsUp, pageDomainsDown)
}

func pageDomainsUp(app core.App) error {
	pages, err := app.FindCollectionByNameOrId("pages")
	if err != nil {
		return err
	}

	domains, err := app.FindCollectionByNameOrId("domains")
	if err != nil {
		return err
	}
	if f, ok := domains.Fields.GetByName("service").(*core.RelationField); ok {
		f.Required = false
	}
	domains.Fields.Add(&core.RelationField{Name: "page", CollectionId: pages.Id, MaxSelect: 1, CascadeDelete: true})
	if err := app.Save(domains); err != nil {
		return err
	}

	claims, err := app.FindCollectionByNameOrId("domain_targets")
	if err != nil {
		return err
	}
	if f, ok := claims.Fields.GetByName("service_id").(*core.TextField); ok {
		f.Required = false
	}
	claims.Fields.Add(&core.TextField{Name: "page_id"})
	return app.Save(claims)
}

func pageDomainsDown(app core.App) error {
	// Page domains and page claims go first: service stays required afterwards.
	if _, err := app.DB().Delete("domains", dbx.Not(dbx.HashExp{"page": ""})).Execute(); err != nil {
		return err
	}
	if _, err := app.DB().Delete("domain_targets", dbx.Not(dbx.HashExp{"page_id": ""})).Execute(); err != nil {
		return err
	}

	claims, err := app.FindCollectionByNameOrId("domain_targets")
	if err != nil {
		return err
	}
	if f, ok := claims.Fields.GetByName("service_id").(*core.TextField); ok {
		f.Required = true
	}
	claims.Fields.RemoveByName("page_id")
	if err := app.Save(claims); err != nil {
		return err
	}

	domains, err := app.FindCollectionByNameOrId("domains")
	if err != nil {
		return err
	}
	domains.Fields.RemoveByName("page")
	if f, ok := domains.Fields.GetByName("service").(*core.RelationField); ok {
		f.Required = true
	}
	return app.Save(domains)
}
