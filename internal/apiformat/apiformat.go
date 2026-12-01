// Package apiformat converts angelbase API documents between JSON, YAML, and TOON.
// The API speaks JSON internally. Clients may send YAML or TOON bodies and ask for YAML
// or TOON responses; this package translates at the edge, keeping key order.
package apiformat

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"strconv"
	"strings"

	"github.com/toon-format/toon-go"
	"go.yaml.in/yaml/v3"
)

// Format is a document format the API can read and write.
type Format string

const (
	JSON Format = "json"
	YAML Format = "yaml"
	TOON Format = "toon"
)

// Formats lists the API's formats in preference order.
var Formats = []Format{JSON, YAML, TOON}

// MediaType is the format's Content-Type.
func (f Format) MediaType() string {
	switch f {
	case YAML:
		return "application/yaml"
	case TOON:
		return "text/toon; charset=utf-8"
	default:
		return "application/json"
	}
}

// FromMediaType names the format of a Content-Type or Accept media range. TOON's media
// type is provisional (text/toon) in its specification.
func FromMediaType(value string) (Format, bool) {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		mediaType = strings.ToLower(strings.TrimSpace(strings.Split(value, ";")[0]))
	}
	switch mediaType {
	case "application/json":
		return JSON, true
	case "application/yaml", "application/x-yaml", "text/yaml", "text/x-yaml":
		return YAML, true
	case "text/toon":
		return TOON, true
	}
	if strings.HasSuffix(mediaType, "+json") {
		return JSON, true
	}
	return "", false
}

// Negotiate picks the response format from an Accept header: the supported media range
// with the highest quality, JSON for wildcards, and JSON when nothing matches.
func Negotiate(accept string) Format {
	best, bestQ := JSON, -1.0
	for _, part := range strings.Split(accept, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		mediaType, params, err := mime.ParseMediaType(part)
		if err != nil {
			continue
		}
		q := 1.0
		if raw, ok := params["q"]; ok {
			if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
				q = parsed
			}
		}
		format, ok := FromMediaType(mediaType)
		if !ok && (mediaType == "*/*" || mediaType == "application/*") {
			format, ok = JSON, true
		}
		if ok && q > 0 && q > bestQ {
			best, bestQ = format, q
		}
	}
	return best
}

// Encode converts a JSON document to the format, keeping object key order.
func Encode(raw []byte, f Format) ([]byte, error) {
	if f == JSON || f == "" {
		return raw, nil
	}
	value, err := DecodeOrdered(raw)
	if err != nil {
		return nil, err
	}
	switch f {
	case YAML:
		var out bytes.Buffer
		encoder := yaml.NewEncoder(&out)
		encoder.SetIndent(2)
		if err := encoder.Encode(yamlNode(value)); err != nil {
			return nil, err
		}
		return out.Bytes(), encoder.Close()
	case TOON:
		out, err := toon.Marshal(toonValue(value))
		if err != nil {
			return nil, err
		}
		return append(out, '\n'), nil
	}
	return nil, fmt.Errorf("unsupported format %q", f)
}

// Decode converts a document in the format to JSON. YAML keeps key order; TOON is read
// through its reference decoder.
func Decode(body []byte, f Format) ([]byte, error) {
	switch f {
	case JSON, "":
		if !json.Valid(body) {
			return nil, errors.New("invalid JSON")
		}
		return body, nil
	case YAML:
		return YAMLToJSON(body)
	case TOON:
		value, err := toon.Decode(body)
		if err != nil {
			return nil, err
		}
		return json.Marshal(value)
	}
	return nil, fmt.Errorf("unsupported format %q", f)
}

// Member is one key of a JSON object, in document order.
type Member struct {
	Key   string
	Value any
}

// Object is a JSON object that keeps its key order.
type Object []Member

// Get returns the value of key and whether it is present.
func (o Object) Get(key string) (any, bool) {
	for _, m := range o {
		if m.Key == key {
			return m.Value, true
		}
	}
	return nil, false
}

// DecodeOrdered reads JSON into Objects, slices, json.Number, strings, booleans, and nil.
func DecodeOrdered(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := readValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("invalid JSON: trailing data")
	}
	return value, nil
}

func readValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	switch token := token.(type) {
	case json.Delim:
		switch token {
		case '{':
			out := Object{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return nil, err
				}
				value, err := readValue(decoder)
				if err != nil {
					return nil, err
				}
				out = append(out, Member{key.(string), value})
			}
			_, err := decoder.Token()
			return out, err
		case '[':
			out := []any{}
			for decoder.More() {
				value, err := readValue(decoder)
				if err != nil {
					return nil, err
				}
				out = append(out, value)
			}
			_, err := decoder.Token()
			return out, err
		}
		return nil, errors.New("invalid JSON")
	default:
		return token, nil
	}
}

func toonValue(value any) any {
	switch value := value.(type) {
	case Object:
		fields := make([]toon.Field, len(value))
		for i, m := range value {
			fields[i] = toon.Field{Key: m.Key, Value: toonValue(m.Value)}
		}
		return toon.Object{Fields: fields}
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = toonValue(item)
		}
		return out
	default:
		return value
	}
}

func yamlNode(value any) *yaml.Node {
	switch value := value.(type) {
	case Object:
		node := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
		for _, m := range value {
			node.Content = append(node.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: m.Key}, yamlNode(m.Value))
		}
		return node
	case []any:
		node := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		for _, item := range value {
			node.Content = append(node.Content, yamlNode(item))
		}
		return node
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(value.String(), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: value.String()}
	case bool:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: strconv.FormatBool(value)}
	case nil:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: fmt.Sprint(value)}
	}
}

// YAMLToJSON converts a YAML document to JSON, keeping key order and expanding anchors.
func YAMLToJSON(body []byte) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	if doc.Kind == 0 {
		return nil, errors.New("empty YAML document")
	}
	var out bytes.Buffer
	if err := writeJSON(&out, &doc); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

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
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag == "!!merge" {
				return fmt.Errorf("line %d: unsupported mapping key", key.Line)
			}
			if seen[key.Value] {
				return fmt.Errorf("line %d: duplicate key %q", key.Line, key.Value)
			}
			seen[key.Value] = true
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
			switch number := value.(type) {
			case int:
				value = json.Number(strconv.Itoa(number))
			case float64:
				value = json.Number(strconv.FormatFloat(number, 'g', -1, 64))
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
