package platform

import "testing"

func TestEdgeConfigurationsRemainInertReferences(t *testing.T) {
	app, service, _ := domainFixture(t)
	edge := kproxyEdge(t, app)
	service, _ = app.FindRecordById("services", service.Id)
	option := mustCreate(t, app, "edge_configs", map[string]any{"name": "reference-cache", "config": map[string]any{"handler": "headers", "response": map[string]any{"set": map[string]any{"X-Reference": []string{"old"}}}}})
	service.Set("edge_configs", []string{option.Id})
	if err := app.Save(service); err != nil {
		t.Fatal(err)
	}
	before, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	option.Set("config", map[string]any{"handler": "static_response", "body": "reference only", "status_code": 418})
	if err = app.Save(option); err != nil {
		t.Fatal(err)
	}
	after, err := renderKproxySnapshot(app, edge)
	if err != nil {
		t.Fatal(err)
	}
	if before.Revision != after.Revision {
		t.Fatal("reference config changed proxy behavior")
	}
	stored, err := app.FindRecordById("edge_configs", option.Id)
	if err != nil || stored.GetString("config") == "" {
		t.Fatal("reference payload lost", err)
	}
	service, err = app.FindRecordById("services", service.Id)
	if err != nil || len(service.GetStringSlice("edge_configs")) != 1 {
		t.Fatal("reference selection lost", err)
	}
}
