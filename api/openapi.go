package api

import (
	_ "embed"
	"sync"

	"angelcloud/backend/internal/apiformat"
)

// OpenAPI is the angelbase API reference. It is the source of truth for the routes API
// keys can call, their access levels, and the abcli command for each. The backend serves
// it as JSON at /api/openapi.json, and the API reference page loads it from there.
//
//go:embed openapi.yaml
var OpenAPI []byte

var openAPIJSON = sync.OnceValues(func() ([]byte, error) { return apiformat.YAMLToJSON(OpenAPI) })

// OpenAPIJSON is the API reference as JSON. Key order is kept, because it is the order
// the reference lists paths and operations in, and YAML anchors are expanded.
func OpenAPIJSON() ([]byte, error) { return openAPIJSON() }
