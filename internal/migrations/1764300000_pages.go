package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	m "ganigeorgiev.com/pocketbase/pocketbase/migrations"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// Pages: a public static website served from a public S3 volume. A page owns a hostname in
// its region's pages domain and a serving policy; a volume owns the files. Reserved page
// names are the names services reserve, so a page never takes a name a service would want.
func init() {
	m.Register(pagesUp, pagesDown)
}

func pagesUp(app core.App) error {
	regions, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		return err
	}
	regions.Fields.Add(&core.TextField{Name: "pages_domain", Max: 253, Pattern: HostnamePattern})
	regions.AddIndex("idx_regions_pages_domain", true, "pages_domain", "pages_domain != ''")
	if err := app.Save(regions); err != nil {
		return err
	}

	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.Add(&core.NumberField{Name: "limit_pages", OnlyInt: true, Min: types.Pointer(-1.0)})
	if err := app.Save(namespaces); err != nil {
		return err
	}

	volumes, err := app.FindCollectionByNameOrId("volumes")
	if err != nil {
		return err
	}

	pages := core.NewBaseCollection("pages")
	// The rules tenantRules gives a tenant collection, plus the superadmin and API key
	// clauses the earlier migrations added to every such collection. The membership and
	// superadmin predicate keeps its own parentheses so the superadmin migration's rollback
	// and reapply (which run after this one) leave it unchanged.
	rule := func(predicate, level string) *string {
		value := "((" + predicate + " || " + superadminClause + ") || " + apiKeyClause("namespace", level) + ")"
		return withUserKeyClause(&value)
	}
	pages.ListRule = rule(readerRule, "read")
	pages.ViewRule = rule(readerRule, "read")
	pages.CreateRule = rule(writerRule, "write")
	pages.UpdateRule = rule(writerRule, "write")
	pages.DeleteRule = rule(writerRule, "delete")
	pages.Fields.Add(
		&core.RelationField{Name: "namespace", CollectionId: namespaces.Id, Required: true, MaxSelect: 1},
		&core.TextField{Name: "name", Required: true, Min: 3, Max: 50, Pattern: DNSLabel},
		&core.RelationField{Name: "region", CollectionId: regions.Id, Required: true, MaxSelect: 1},
		&core.RelationField{Name: "volume", CollectionId: volumes.Id, MaxSelect: 1},
		&core.BoolField{Name: "spa"},
		&core.BoolField{Name: "enabled"},
	)
	addTimestamps(pages)
	pages.AddIndex("idx_pages_namespace_name", true, "namespace, name", "")
	pages.AddIndex("idx_pages_volume", true, "volume", "volume != ''")
	return app.Save(pages)
}

func pagesDown(app core.App) error {
	pages, err := app.FindCollectionByNameOrId("pages")
	if err != nil {
		return err
	}
	if err := app.Delete(pages); err != nil {
		return err
	}

	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		return err
	}
	namespaces.Fields.RemoveByName("limit_pages")
	if err := app.Save(namespaces); err != nil {
		return err
	}

	regions, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		return err
	}
	regions.RemoveIndex("idx_regions_pages_domain")
	regions.Fields.RemoveByName("pages_domain")
	return app.Save(regions)
}
