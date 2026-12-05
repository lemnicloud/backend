package abcli

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"

	"angelcloud/backend/api"
)

type schema struct {
	Ref                 string `json:"$ref"`
	Format, Description string
	Type                json.RawMessage
	Properties          map[string]schema
	AllOf, OneOf, AnyOf []schema
	Enum                []any
}

func (s schema) scalar() string {
	switch string(s.Type) {
	case `"string"`, `"boolean"`, `"integer"`, `"number"`:
		return strings.Trim(string(s.Type), `"`)
	default:
		return ""
	}
}

type parameter struct {
	Ref                   string `json:"$ref"`
	Name, In, Description string
	Schema                schema
}

type mediaType struct {
	Schema, Example json.RawMessage
}

// display is how human output presents an operation's records: the table columns in
// order, and the relations to expand into the named field of the related record.
type display struct {
	Columns []string
	Expand  map[string]string
}

type operation struct {
	Name    string   `json:"x-cli"`
	Intents []string `json:"x-cli-intents"`
	Level   string   `json:"x-access-level"`
	Display *display `json:"x-display"`
	// Wait adds --wait and --timeout: follow the deployment the command returns.
	Wait bool `json:"x-cli-wait"`
	// SideEffectFree marks a Write-level command that changes nothing, such as reading a
	// service's operations. Its key level stays Write, but the read-only MCP tool runs it.
	SideEffectFree       bool `json:"x-cli-read-only"`
	Summary, Description string
	Parameters           []parameter
	RequestBody          struct {
		Required bool
		Content  map[string]mediaType
	}
}

type command struct {
	operation
	Method, Path string
	PathArgs     []parameter
	Query        map[string]parameter
	// NamespaceQuery marks a list that the selected namespace narrows.
	NamespaceQuery bool
	JSONBody       bool
	BodyFields     map[string]schema
	Files          map[string]schema
}

type catalog struct {
	commands map[string]command
	schemas  map[string]json.RawMessage
}

var pathField = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

func kebab(name string) string {
	var out strings.Builder
	for _, c := range name {
		switch {
		case c == '_':
			out.WriteByte('-')
		case c >= 'A' && c <= 'Z':
			out.WriteByte('-')
			out.WriteRune(c + ('a' - 'A'))
		default:
			out.WriteRune(c)
		}
	}
	return out.String()
}

var loadCatalog = sync.OnceValues(func() (catalog, error) {
	data, err := api.OpenAPIJSON()
	if err != nil {
		return catalog{}, err
	}
	var spec struct {
		Paths      map[string]map[string]json.RawMessage
		Components struct {
			Parameters map[string]parameter
			Schemas    map[string]json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		return catalog{}, err
	}
	schemas := make(map[string]schema, len(spec.Components.Schemas))
	for name, raw := range spec.Components.Schemas {
		var definition schema
		if err := json.Unmarshal(raw, &definition); err != nil {
			return catalog{}, fmt.Errorf("schema %s: %w", name, err)
		}
		schemas[name] = definition
	}
	commands := map[string]command{}
	for path, item := range spec.Paths {
		var shared []parameter
		if raw := item["parameters"]; raw != nil {
			if err := json.Unmarshal(raw, &shared); err != nil {
				return catalog{}, fmt.Errorf("%s: %w", path, err)
			}
		}
		for key, raw := range item {
			method := strings.ToUpper(key)
			switch method {
			case "GET", "POST", "PUT", "PATCH", "DELETE":
			default:
				continue
			}
			var op operation
			if err := json.Unmarshal(raw, &op); err != nil {
				return catalog{}, fmt.Errorf("%s %s: %w", method, path, err)
			}
			if op.Name == "" {
				continue
			}
			if _, exists := commands[op.Name]; exists || !strings.HasPrefix(path, "/api/") {
				return catalog{}, fmt.Errorf("invalid CLI mapping %q for %s %s", op.Name, method, path)
			}
			if op.SideEffectFree && (op.Level != "write" || (method != "GET" && method != "POST")) {
				return catalog{}, fmt.Errorf("%s: x-cli-read-only is for Write-level GET or POST commands", op.Name)
			}
			cmd := command{operation: op, Method: method, Path: path, Query: map[string]parameter{}}
			pathParams := map[string]parameter{}
			for _, param := range append(slices.Clone(shared), op.Parameters...) {
				if param.Ref != "" {
					ref := strings.TrimPrefix(param.Ref, "#/components/parameters/")
					var ok bool
					param, ok = spec.Components.Parameters[ref]
					if !ok {
						return catalog{}, fmt.Errorf("%s: unknown parameter %s", op.Name, ref)
					}
					param.Ref = ref
				}
				switch param.In {
				case "path":
					pathParams[param.Name] = param
				case "query":
					// The namespace list filter comes from --namespace, not a flag of its own.
					if param.Ref == "Namespace" {
						cmd.NamespaceQuery = true
						continue
					}
					cmd.Query[kebab(param.Name)] = param
				}
			}
			for _, part := range pathField.FindAllStringSubmatch(path, -1) {
				param, ok := pathParams[part[1]]
				if !ok {
					return catalog{}, fmt.Errorf("%s: missing path parameter %s", op.Name, part[1])
				}
				if param.Ref == "NamespaceId" || path == "/api/collections/namespaces/records/{id}" {
					param.Ref = "NamespaceId"
				}
				cmd.PathArgs = append(cmd.PathArgs, param)
			}
			if body, ok := op.RequestBody.Content["application/json"]; ok {
				cmd.JSONBody = true
				var definition schema
				if err := json.Unmarshal(body.Schema, &definition); err != nil {
					return catalog{}, fmt.Errorf("%s JSON body: %w", op.Name, err)
				}
				cmd.BodyFields = schemaFields(definition, schemas, map[string]bool{})
			}
			if body, ok := op.RequestBody.Content["multipart/form-data"]; ok {
				var definition schema
				if err := json.Unmarshal(body.Schema, &definition); err != nil {
					return catalog{}, fmt.Errorf("%s multipart body: %w", op.Name, err)
				}
				cmd.Files = schemaFields(definition, schemas, map[string]bool{})
			}
			commands[op.Name] = cmd
		}
	}
	return catalog{commands: commands, schemas: spec.Components.Schemas}, nil
})

func schemaFields(s schema, components map[string]schema, visiting map[string]bool) map[string]schema {
	fields := map[string]schema{}
	if ref := strings.TrimPrefix(s.Ref, "#/components/schemas/"); ref != "" && !visiting[ref] {
		visiting[ref] = true
		maps.Copy(fields, schemaFields(components[ref], components, visiting))
		delete(visiting, ref)
	}
	for _, variants := range [][]schema{s.AllOf, s.OneOf, s.AnyOf} {
		for _, variant := range variants {
			maps.Copy(fields, schemaFields(variant, components, visiting))
		}
	}
	maps.Copy(fields, s.Properties)
	return fields
}
