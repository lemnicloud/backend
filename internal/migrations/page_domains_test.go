package migrations

import (
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

func TestPageDomainsMigration(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(app.Cleanup)

	domains, err := app.FindCollectionByNameOrId("domains")
	if err != nil {
		t.Fatal(err)
	}
	service, _ := domains.Fields.GetByName("service").(*core.RelationField)
	if service == nil || service.Required {
		t.Error("domains.service should be optional and still a relation")
	}
	if domains.Fields.GetByName("page") == nil {
		t.Error("domains has no page relation")
	}
	claims, err := app.FindCollectionByNameOrId("domain_targets")
	if err != nil {
		t.Fatal(err)
	}
	claim, _ := claims.Fields.GetByName("service_id").(*core.TextField)
	if claim == nil || claim.Required {
		t.Error("domain_targets.service_id should be optional")
	}
	if claims.Fields.GetByName("page_id") == nil {
		t.Error("domain_targets has no page_id")
	}

	// A page domain and its claim survive the up migration and are removed by the down one.
	if _, err := app.DB().Insert("domains", dbx.Params{"id": "domainaaaaaaaa1", "namespace": "namespaceaaaaaa", "page": "pageaaaaaaaaaa1", "hostname": "app.example.com", "status": "pending"}).Execute(); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB().Insert("domain_targets", dbx.Params{"id": "claimaaaaaaaaaa", "hostname": "docs.tenant.pages.example.com", "page_id": "pageaaaaaaaaaa1"}).Execute(); err != nil {
		t.Fatal(err)
	}
	if err := pageDomainsDown(app); err != nil {
		t.Fatal(err)
	}
	if n, _ := app.CountRecords("domains", dbx.HashExp{"page": "pageaaaaaaaaaa1"}); n != 0 {
		t.Error("the down migration kept a page domain")
	}
	if n, _ := app.CountRecords("domain_targets", dbx.HashExp{"page_id": "pageaaaaaaaaaa1"}); n != 0 {
		t.Error("the down migration kept a page claim")
	}
	domains, _ = app.FindCollectionByNameOrId("domains")
	if f, ok := domains.Fields.GetByName("service").(*core.RelationField); !ok || !f.Required {
		t.Error("the down migration left domains.service optional")
	}
	claims, _ = app.FindCollectionByNameOrId("domain_targets")
	if f, ok := claims.Fields.GetByName("service_id").(*core.TextField); !ok || !f.Required {
		t.Error("the down migration left service_id optional")
	}
}
