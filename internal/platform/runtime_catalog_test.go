package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Validate the actual catalog payload, not a separately maintained approximation.
// This catches fields that pass local file-shape validation but violate runtime
// kind rules at record creation (for example smoke_tests on a base).
func TestCatalogRPCBasesPassBackendValidation(t *testing.T) {
	for _, name := range []string{"base-15-1-r7"} {
		t.Run(name, func(t *testing.T) { validateCatalogBase(t, name) })
	}
}

func validateCatalogBase(t *testing.T, name string) {
	t.Helper()
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "x", "cpu_overcommit": 1, "memory_overcommit": 1})
	payload := catalogRuntimePayload(t, name)
	payload["pools"] = []string{pool.Id}
	base, err := create(t, app, "runtimes", payload)
	if err != nil {
		t.Fatalf("catalog %s rejected by backend: %v", name, err)
	}
	if base.GetString("definition_hash") == "" {
		t.Fatal("base definition not hashed")
	}
	versions, err := app.FindAllRecords("runtime_versions")
	if err != nil || len(versions) != 1 {
		t.Fatalf("queued versions=%d err=%v", len(versions), err)
	}
}

func catalogRuntimePayload(t *testing.T, name string) map[string]any {
	t.Helper()
	tree := filepath.Join("..", "..", "..", "runtimes", "catalog", name)
	raw, err := os.ReadFile(filepath.Join(tree, "runtime.json"))
	if os.IsNotExist(err) {
		t.Skip("runtimes catalog not checked out beside backend")
	}
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Runtime       map[string]any   `json:"runtime"`
		Files         []map[string]any `json:"files"`
		SetupCommands []string         `json:"setup_commands"`
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	for _, file := range manifest.Files {
		contents, err := os.ReadFile(filepath.Join(tree, file["source"].(string)))
		if err != nil {
			t.Fatal(err)
		}
		delete(file, "source")
		file["contents"] = string(contents)
	}
	manifest.Runtime["files"] = manifest.Files
	if manifest.SetupCommands == nil {
		manifest.Runtime["setup_commands"] = nil
	} else {
		commands := make([]string, 0, len(manifest.SetupCommands))
		for _, source := range manifest.SetupCommands {
			contents, err := os.ReadFile(filepath.Join(tree, source))
			if err != nil {
				t.Fatal(err)
			}
			commands = append(commands, string(contents))
		}
		manifest.Runtime["setup_commands"] = commands
	}
	return manifest.Runtime
}

func TestCatalogWordPressPassesBackendValidation(t *testing.T) {
	app := newApp(t)
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "x", "cpu_overcommit": 1, "memory_overcommit": 1})
	basePayload := catalogRuntimePayload(t, "base-15-1-r7")
	basePayload["pools"] = []string{pool.Id}
	base, err := create(t, app, "runtimes", basePayload)
	if err != nil {
		t.Fatal(err)
	}
	child := catalogRuntimePayload(t, "wordpress")
	child["parent"] = base.Id
	child["pools"] = []string{pool.Id}
	wordpress, err := create(t, app, "runtimes", child)
	if err != nil {
		t.Fatalf("WordPress catalog rejected: %v", err)
	}
	if !modelRuntime(wordpress).OnDemand {
		t.Fatal("expected WordPress to advertise on-demand support")
	}
	versions, err := app.CountRecords("runtime_versions")
	if err != nil {
		t.Fatal(err)
	}
	hash := wordpress.GetString("definition_hash")
	wordpress.Set("ondemand", false)
	if err := app.Save(wordpress); err != nil {
		t.Fatal(err)
	}
	if modelRuntime(wordpress).OnDemand || wordpress.GetString("definition_hash") != hash {
		t.Fatal("changing on-demand support must update the catalog and preserve the template hash")
	}
	after, err := app.CountRecords("runtime_versions")
	if err != nil || after != versions {
		t.Fatalf("catalog-only change queued a runtime build: before=%d after=%d err=%v", versions, after, err)
	}
	base.Set("ondemand", true)
	if err := app.Save(base); err == nil {
		t.Fatal("base runtime accepted on-demand support")
	}
}
