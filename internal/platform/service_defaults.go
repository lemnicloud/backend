package platform

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// seedRuntimeDefaultPorts gives a new web service the runtime's default extra
// listeners when the create request did not send additional_ports. The caller
// creates the matching routes after the service row exists.
func seedRuntimeDefaultPorts(app core.App, svc *core.Record) bool {
	if svc.GetString("type") != "web" {
		return false
	}
	runtime, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		return false
	}
	ports, err := parseDefaultAdditionalPorts(runtime.GetString("default_additional_ports"), runtime.GetInt("default_port"))
	if err != nil || len(ports) == 0 {
		return false
	}
	primary := svc.GetInt("port")
	if primary == 0 {
		primary = defaultServicePort(app, svc)
	}
	var values []map[string]any
	for i, port := range ports {
		if port.Port == primary {
			continue
		}
		value := map[string]any{"slot": i + 1, "port": port.Port}
		if port.Label != "" {
			value["label"] = port.Label
		}
		values = append(values, value)
	}
	if len(values) == 0 {
		return false
	}
	svc.Set("additional_ports", values)
	return true
}

// createRuntimeDefaultRoutes inserts the runtime's default path rules for the
// listeners the service actually has. It runs after the service is saved, in
// the same transaction as the create, so a failure removes the service too.
func createRuntimeDefaultRoutes(app core.App, svc *core.Record) error {
	if svc.GetString("type") != "web" {
		return nil
	}
	runtime, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil {
		return nil
	}
	ports, err := parseDefaultAdditionalPorts(runtime.GetString("default_additional_ports"), runtime.GetInt("default_port"))
	if err != nil || len(ports) == 0 {
		return nil
	}
	configured := map[int]bool{}
	for _, port := range additionalPorts(svc) {
		configured[port.Slot] = true
	}
	for i, port := range ports {
		slot := i + 1
		if !configured[slot] {
			continue
		}
		for _, route := range port.Routes {
			if _, err := newRecord(app, "service_routes", map[string]any{
				"service": svc.Id, "namespace": svc.GetString("namespace"),
				"path": route.Path, "target": svc.Id, "target_port": slot,
				"strip_path": route.StripPath, "exact": route.Exact,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
