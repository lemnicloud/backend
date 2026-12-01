package api

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenAPIJSON(t *testing.T) {
	raw, err := OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string `json:"openapi"`
		Info    struct{ Title string }
		Paths   map[string]map[string]json.RawMessage
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var deploy struct {
		OperationID string         `json:"operationId"`
		Level       string         `json:"x-access-level"`
		CLI         string         `json:"x-cli"`
		Responses   map[string]any `json:"responses"`
	}
	if err := json.Unmarshal(doc.Paths["/api/services/{id}/deploy"]["post"], &deploy); err != nil {
		t.Fatal(err)
	}
	if doc.OpenAPI != "3.1.0" || doc.Info.Title != "angelbase API" {
		t.Fatalf("unexpected document header %q %q", doc.OpenAPI, doc.Info.Title)
	}
	if deploy.OperationID != "requestDeploy" || deploy.Level != "write" || deploy.CLI != "services deploy" {
		t.Fatalf("unexpected deploy operation: %+v", deploy)
	}
	// YAML anchors are expanded, so shared responses appear on each operation.
	if _, ok := deploy.Responses["401"]; !ok {
		t.Fatal("expected anchored responses to be expanded")
	}
}

// The reference lists paths and operations in the spec's order, so the JSON keeps it.
func TestOpenAPIJSONKeepsOrder(t *testing.T) {
	raw, err := OpenAPIJSON()
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	order := []string{`"openapi":"3.1.0","info":`, `"/api/collections/services/records/{id}":{"get":`, `"patch":`, `"delete":`}
	at := 0
	for _, want := range order {
		i := strings.Index(s[at:], want)
		if i < 0 {
			t.Fatalf("%s is missing or out of order", want)
		}
		at += i
	}
	var anyDoc map[string]any
	if err := json.Unmarshal(raw, &anyDoc); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
}
