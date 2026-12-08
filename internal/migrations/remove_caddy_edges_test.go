package migrations

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	"strings"
	"testing"
)

func TestRemoveCaddyEdgeFieldsPreservesTLS(t *testing.T) {
	app, err := tests.NewTestApp(testDataDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer app.Cleanup()
	col, err := app.FindCollectionByNameOrId("edges")
	if err != nil {
		t.Fatal(err)
	}
	// Reintroduce the old columns to exercise upgrading an existing installation.
	for _, name := range []string{"tls_certificate", "tls_key"} {
		col.Fields.Add(&core.TextField{Name: name})
	}
	col.Fields.Add(&core.JSONField{Name: "tls_dns_provider"}, &core.TextField{Name: "admin_url"}, &core.TextField{Name: "driver"})
	if err = app.Save(col); err != nil {
		t.Fatal(err)
	}
	edge := core.NewRecord(col)
	edge.Set("name", "migration-edge")
	edge.Set("tls_certificate", "/cert.pem")
	edge.Set("tls_key", "/key.pem")
	edge.Set("tls_dns_provider", map[string]any{"name": "cloudflare", "api_token": "{env.CLOUDFLARE_API_TOKEN}"})
	edge.Set("token_hash", "retained-hash")
	edge.Set("applied_config", "retained-revision")
	// Edges have a region since 1763711000_regions, which this test's database already has.
	regions, err := app.FindCollectionByNameOrId("regions")
	if err != nil {
		t.Fatal(err)
	}
	region := core.NewRecord(regions)
	region.Load(map[string]any{"name": "test1", "display_name": "Test", "country": "SG", "services_domain": "apps.test", "enabled": true})
	if err = app.Save(region); err != nil {
		t.Fatal(err)
	}
	edge.Set("region", region.Id)
	if err = app.Save(edge); err != nil {
		t.Fatal(err)
	}
	configs, err := app.FindCollectionByNameOrId("edge_configs")
	if err != nil {
		t.Fatal(err)
	}
	config := core.NewRecord(configs)
	config.Set("name", "legacy-cache")
	config.Set("config", map[string]any{"handler": "encode"})
	if err = app.Save(config); err != nil {
		t.Fatal(err)
	}
	if err = app.RunInTransaction(removeCaddyEdges); err != nil {
		t.Fatal(err)
	}
	edge, err = app.FindRecordById("edges", edge.Id)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{"certificate_file": "/cert.pem", "private_key_file": "/key.pem", "dns_provider": "cloudflare", "dns_token_env": "CLOUDFLARE_API_TOKEN", "token_hash": "retained-hash", "applied_config": "retained-revision"} {
		if edge.GetString(key) != want {
			t.Fatal("lost edge setting", key)
		}
	}
	for _, name := range []string{"admin_url", "admin_block", "driver", "caddy_apps", "applied_revision", "tls_dns_provider", "tls_certificate", "tls_key", "server_cert_fingerprint", "client_key_ref"} {
		if edge.Collection().Fields.GetByName(name) != nil {
			t.Fatal("legacy field retained", name)
		}
	}
	config, err = app.FindRecordById("edge_configs", config.Id)
	if err != nil || !strings.Contains(config.GetString("config"), "encode") || config.GetString("name") != "legacy-cache" {
		t.Fatal("reference configuration or UI metadata lost", err)
	}

}
