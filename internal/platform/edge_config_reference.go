package platform

import (
	"encoding/json"
	"errors"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"strings"
)

// Legacy configuration syntax is retained for reference only; kproxy ignores it.
var serviceProxyReserved = map[string]bool{
	"handler":        true,
	"upstreams":      true,
	"load_balancing": true,
	"health_checks":  true,
}

func proxyObject(raw string) (map[string]any, error) {
	if raw == "" || raw == "null" {
		return nil, errors.New("config must be a JSON object")
	}
	extra := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &extra); err != nil || extra == nil {
		return nil, errors.New("config must be a JSON object")
	}
	return extra, nil
}

func validateEdgeConfig(raw string) error {
	if _, err := parseEdgeHandlers(raw); err != nil {
		return validation.NewError("validation_edge_config", err.Error())
	}
	return nil
}

// parseEdgeHandlers accepts one Caddy handler object, or a list of them.
// Each object needs a string handler name.
func parseEdgeHandlers(raw string) ([]any, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, errors.New("add a Caddy handler")
	}
	var value any
	if err := json.Unmarshal([]byte(raw), &value); err != nil {
		return nil, errors.New("config must be a JSON object or a list of them")
	}
	switch v := value.(type) {
	case map[string]any:
		if err := requireEdgeHandler(v); err != nil {
			return nil, err
		}
		return []any{v}, nil
	case []any:
		if len(v) == 0 {
			return nil, errors.New("add a Caddy handler")
		}
		for _, item := range v {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("each entry must be a Caddy handler object")
			}
			if err := requireEdgeHandler(obj); err != nil {
				return nil, err
			}
		}
		return v, nil
	default:
		return nil, errors.New("config must be a JSON object or a list of them")
	}
}

func requireEdgeHandler(obj map[string]any) error {
	name, ok := obj["handler"].(string)
	if !ok || name == "" {
		return errors.New("each handler needs a string handler name")
	}
	return nil
}
