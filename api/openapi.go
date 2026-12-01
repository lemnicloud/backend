package api

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"

	"go.yaml.in/yaml/v3"
)

// OpenAPI is the angelbase API reference. It is the source of truth for the routes API
// keys can call, their access levels, and the abcli command for each. The backend serves
// it as JSON at /api/openapi.json, and the API reference page loads it from there.
//
//go:embed openapi.yaml
var OpenAPI []byte

var openAPIJSON = sync.OnceValues(func() ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(OpenAPI, &doc); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := writeJSON(&out, &doc); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
})

// OpenAPIJSON is the API reference as JSON. Key order is kept, because it is the order
// the reference lists paths and operations in, and YAML anchors are expanded.
func OpenAPIJSON() ([]byte, error) { return openAPIJSON() }

func writeJSON(out *bytes.Buffer, n *yaml.Node) error {
	switch n.Kind {
	case yaml.DocumentNode:
		if len(n.Content) != 1 {
			return fmt.Errorf("line %d: expected one document", n.Line)
		}
		return writeJSON(out, n.Content[0])
	case yaml.AliasNode:
		return writeJSON(out, n.Alias)
	case yaml.MappingNode:
		out.WriteByte('{')
		for i := 0; i+1 < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag == "!!merge" {
				return fmt.Errorf("line %d: unsupported mapping key", key.Line)
			}
			if i > 0 {
				out.WriteByte(',')
			}
			name, _ := json.Marshal(key.Value)
			out.Write(name)
			out.WriteByte(':')
			if err := writeJSON(out, n.Content[i+1]); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	case yaml.SequenceNode:
		out.WriteByte('[')
		for i, item := range n.Content {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeJSON(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case yaml.ScalarNode:
		var value any
		switch n.ShortTag() {
		case "!!str", "!!binary", "!!timestamp":
			value = n.Value
		case "!!null":
			value = nil
		case "!!bool", "!!int", "!!float":
			if err := n.Decode(&value); err != nil {
				return err
			}
			if f, ok := value.(float64); ok && f == float64(int64(f)) {
				value = json.Number(strconv.FormatInt(int64(f), 10))
			}
		default:
			return fmt.Errorf("line %d: unsupported scalar tag %s", n.Line, n.ShortTag())
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		out.Write(raw)
	default:
		return fmt.Errorf("line %d: unsupported YAML node", n.Line)
	}
	return nil
}
