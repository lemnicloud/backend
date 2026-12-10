package platform

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func runtimeWithDefaultPorts(t *testing.T, app core.App, ports any) (*core.Record, error) {
	t.Helper()
	pool := mustCreate(t, app, "runner_pools", map[string]any{"name": "ports", "cpu_overcommit": 1, "memory_overcommit": 1})
	return create(t, app, "runtimes", map[string]any{
		"name": "odoo", "base_packages": []string{"FreeBSD-set-minimal-jail"}, "pools": []string{pool.Id},
		"enabled": true, "default_port": 8069, "default_additional_ports": ports,
	})
}

func TestRuntimeDefaultAdditionalPorts(t *testing.T) {
	app := newApp(t)
	rt, err := runtimeWithDefaultPorts(t, app, []map[string]any{
		{"port": 8072, "label": "websocket", "routes": []map[string]any{
			{"path": "websocket"},
			{"path": "/ws", "exact": true, "strip_path": true},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	mr := modelRuntime(rt)
	if mr.DefaultPort != 8069 || len(mr.DefaultAdditionalPorts) != 1 {
		t.Fatalf("default ports = %+v", mr.DefaultAdditionalPorts)
	}
	listener := mr.DefaultAdditionalPorts[0]
	if listener.Port != 8072 || listener.Label != "websocket" || len(listener.Routes) != 2 {
		t.Fatalf("listener = %+v", listener)
	}
	if listener.Routes[0].Path != "/websocket" || listener.Routes[0].Exact {
		t.Fatalf("path was not normalized: %+v", listener.Routes[0])
	}
	if !listener.Routes[1].Exact || !listener.Routes[1].StripPath {
		t.Fatalf("route flags were lost: %+v", listener.Routes[1])
	}
}

func TestRuntimeDefaultAdditionalPortsRejectsInvalid(t *testing.T) {
	cases := []struct {
		name  string
		ports any
	}{
		{"primary conflict", []map[string]any{{"port": 8069}}},
		{"duplicate port", []map[string]any{{"port": 8072}, {"port": 8072}}},
		{"reserved route", []map[string]any{{"port": 8072, "routes": []map[string]any{{"path": "/.well-known/angelbase"}}}}},
		{"bad port", []map[string]any{{"port": 0}}},
		{"too many listeners", map[string]any{}},
	}
	for _, tc := range cases {
		if tc.name == "too many listeners" {
			listeners := make([]map[string]any, maxRuntimeDefaultPorts+1)
			for i := range listeners {
				listeners[i] = map[string]any{"port": 9000 + i}
			}
			tc.ports = listeners
		}
		t.Run(tc.name, func(t *testing.T) {
			app := newApp(t)
			if _, err := runtimeWithDefaultPorts(t, app, tc.ports); err == nil {
				t.Fatal("invalid default ports were accepted")
			}
		})
	}
}
