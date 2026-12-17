package platform

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

type templateCases struct {
	Base  json.RawMessage `json:"base"`
	Cases []struct {
		Name    string         `json:"name"`
		Set     map[string]any `json:"set"`
		Remove  []string       `json:"remove"`
		Problem string         `json:"problem"`
	} `json:"cases"`
}

func readTemplateCases(t *testing.T) templateCases {
	t.Helper()
	raw, err := os.ReadFile("testdata/service_templates.json")
	if err != nil {
		t.Fatal(err)
	}
	var out templateCases
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// editTemplate sets or removes the value at a path such as /steps/1/label.
func editTemplate(node any, path []string, value any, remove bool) any {
	if len(path) == 0 {
		return value
	}
	last := len(path) == 1
	switch node := node.(type) {
	case map[string]any:
		if last && remove {
			delete(node, path[0])
		} else {
			node[path[0]] = editTemplate(node[path[0]], path[1:], value, remove)
		}
		return node
	case []any:
		i, _ := strconv.Atoi(path[0])
		if last && remove {
			return slices.Delete(node, i, i+1)
		}
		node[i] = editTemplate(node[i], path[1:], value, remove)
		return node
	}
	panic("no such path")
}

// The console runs the same cases, so both sides refuse the same definitions.
func TestServiceTemplateDefinitions(t *testing.T) {
	cases := readTemplateCases(t)
	for _, c := range cases.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var definition any
			_ = json.Unmarshal(cases.Base, &definition)
			for path, value := range c.Set {
				definition = editTemplate(definition, strings.Split(path, "/")[1:], value, false)
			}
			for _, path := range c.Remove {
				definition = editTemplate(definition, strings.Split(path, "/")[1:], nil, true)
			}
			raw, _ := json.Marshal(definition)
			var template *serviceTemplate
			if err := json.Unmarshal(raw, &template); err != nil {
				t.Fatal(err)
			}
			problems := strings.Join(template.problems(), " ")
			if (c.Problem == "") != (problems == "") || !strings.Contains(problems, c.Problem) {
				t.Fatalf("wanted %q, got %q", c.Problem, problems)
			}
			if err := validateServiceTemplate("example", raw); (err == nil) != (c.Problem == "") {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

func TestServiceTemplatesInRuntimesRepository(t *testing.T) {
	files, _ := filepath.Glob("../../../runtimes/templates/*/template.json")
	if len(files) == 0 {
		t.Skip("the runtimes repository isn't beside this one")
	}
	for _, file := range files {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := validateServiceTemplate(filepath.Base(filepath.Dir(file)), raw); err != nil {
			t.Errorf("%s: %v", file, err)
		}
	}
}

func TestServiceTemplatesAreServedWhenEnabled(t *testing.T) {
	app := newApp(t)
	base := string(readTemplateCases(t).Base)
	named := func(name string) string {
		return strings.Replace(base, `"name": "example"`, `"name": "`+name+`"`, 1)
	}
	for name, definition := range map[string]string{
		"other":   base, // The names differ.
		"example": strings.Replace(base, `"title": "Example"`, `"title": "Example", "script": "alert(1)"`, 1),
		"broken":  `{"format": 1, "name": "broken"}`,
		"list":    `[]`,
		"null":    `null`,
	} {
		if _, err := create(t, app, "service_templates", map[string]any{"name": name, "definition": definition}); err == nil {
			t.Errorf("%s: a broken definition was saved", name)
		}
	}
	mustCreate(t, app, "service_templates", map[string]any{"name": "last", "definition": named("last"), "enabled": true, "sort_order": 2})
	mustCreate(t, app, "service_templates", map[string]any{"name": "first", "definition": named("first"), "enabled": true, "sort_order": 1})
	hidden := mustCreate(t, app, "service_templates", map[string]any{"name": "hidden", "definition": named("hidden")})

	if _, err := newUser(t, app, "erin"); err != nil {
		t.Fatal(err)
	}
	token := userToken(t, app, "erin")
	list := func() string {
		var out struct {
			Items []struct{ Name string } `json:"items"`
		}
		if err := json.Unmarshal(activityCall(t, app, token, "GET", "/api/platform/service-templates", "", 200), &out); err != nil {
			t.Fatal(err)
		}
		names := []string{}
		for _, item := range out.Items {
			names = append(names, item.Name)
		}
		return strings.Join(names, " ")
	}
	if got := list(); got != "first last" {
		t.Fatalf("templates: %q", got)
	}
	activityCall(t, app, "", "GET", "/api/platform/service-templates", "", 401)
	activityCall(t, app, token, "GET", "/api/collections/service_templates/records", "", 403)
	activityCall(t, app, token, "PATCH", "/api/collections/service_templates/records/"+hidden.Id, `{"enabled":true}`, 403)
	if n, _ := app.CountRecords("activity_events"); n != 0 {
		t.Fatalf("templates made %d activity events", n)
	}

	// Rules that tighten later must not stop an operator switching a template off, only on.
	first, _ := app.FindFirstRecordByData("service_templates", "name", "first")
	if _, err := app.DB().NewQuery(`UPDATE service_templates SET definition = '{"format":0,"name":"first"}' WHERE id = {:id}`).Bind(map[string]any{"id": first.Id}).Execute(); err != nil {
		t.Fatal(err)
	}
	first, _ = app.FindRecordById("service_templates", first.Id)
	first.Set("enabled", false)
	if err := app.Save(first); err != nil {
		t.Fatalf("a template couldn't be switched off: %v", err)
	}
	first, _ = app.FindRecordById("service_templates", first.Id)
	first.Set("enabled", true)
	if err := app.Save(first); err == nil {
		t.Fatal("a broken template was switched on")
	}
	if got := list(); got != "last" {
		t.Fatalf("templates: %q", got)
	}
}
