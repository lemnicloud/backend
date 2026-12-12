package migrations

import (
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestPagesMigration(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	pages, err := app.FindCollectionByNameOrId("pages")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"namespace", "name", "region", "volume", "spa", "enabled", "created", "updated"} {
		if pages.Fields.GetByName(name) == nil {
			t.Errorf("the pages collection has no %s field", name)
		}
	}
	indexes := fmt.Sprint(pages.Indexes)
	for _, name := range []string{"idx_pages_namespace_name", "idx_pages_volume"} {
		if !strings.Contains(indexes, name) {
			t.Errorf("the pages collection has no %s index", name)
		}
	}
	regions, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		t.Fatal(err)
	}
	if regions.Fields.GetByName("pages_domain") == nil || !strings.Contains(fmt.Sprint(regions.Indexes), "idx_regions_pages_domain") {
		t.Error("regions has no pages_domain field or index")
	}
	namespaces, err := app.FindCollectionByNameOrId("namespaces")
	if err != nil {
		t.Fatal(err)
	}
	if namespaces.Fields.GetByName("limit_pages") == nil {
		t.Error("namespaces has no limit_pages field")
	}

	insert := func(id, namespace, name, volume string) error {
		_, err := app.DB().Insert("pages", dbx.Params{
			"id": id, "namespace": namespace, "name": name, "region": "regionaaaaaaaaa", "volume": volume,
		}).Execute()
		return err
	}
	if err := insert("pageaaaaaaaaaa1", "namespaceaaaaaa", "blog", ""); err != nil {
		t.Fatal(err)
	}
	if err := insert("pageaaaaaaaaaa2", "namespaceaaaaaa", "blog", ""); err == nil {
		t.Error("a duplicate name in one namespace was allowed")
	}
	if err := insert("pageaaaaaaaaaa3", "namespacebbbbbb", "blog", ""); err != nil {
		t.Errorf("a name was unique across namespaces, not per namespace: %v", err)
	}
	// Two pages with no volume are fine.
	if err := insert("pageaaaaaaaaaa4", "namespaceaaaaaa", "shop", ""); err != nil {
		t.Errorf("two pages with no volume: %v", err)
	}
	if err := insert("pageaaaaaaaaaa5", "namespaceaaaaaa", "docs", "volumeaaaaaaaaa"); err != nil {
		t.Fatal(err)
	}
	// Pages may share a volume since 1764600000_pages_share_volumes.
	if err := insert("pageaaaaaaaaaa6", "namespacebbbbbb", "docs", "volumeaaaaaaaaa"); err != nil {
		t.Errorf("two pages couldn't share a volume: %v", err)
	}
}
