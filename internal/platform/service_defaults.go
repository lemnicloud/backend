package platform

import (
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// runtimeDefaultPortValues is the additional_ports value a web service gets
// from its runtime's defaults, or nil when the runtime declares none (or only
// the service's primary port).
func runtimeDefaultPortValues(app core.App, svc *core.Record) []map[string]any {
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
	return values
}

// seedRuntimeDefaultPorts gives a new web service the runtime's default extra
// listeners when the create request did not send additional_ports.
func seedRuntimeDefaultPorts(app core.App, svc *core.Record) bool {
	values := runtimeDefaultPortValues(app, svc)
	if len(values) == 0 {
		return false
	}
	svc.Set("additional_ports", values)
	return true
}

// runtimeDefaultsSeededKey marks a create request whose additional_ports came
// from seedRuntimeDefaultPorts rather than from the caller.
const runtimeDefaultsSeededKey = "runtimeDefaultsSeeded"

// runtimeDefaultsSeeded reports whether this create request's additional_ports
// are the runtime defaults the backend filled in. Those are the platform's
// choice, not a port change by the caller, and they get the default routes.
func runtimeDefaultsSeeded(e *core.RecordRequestEvent) bool {
	seeded, _ := e.Get(runtimeDefaultsSeededKey).(bool)
	return seeded
}

// createRuntimeDefaultRoutes inserts the runtime's default path rules for the
// listeners the service actually has. The service commit calls it after the
// insert, inside the activity commit transaction, so a failure rolls the
// service back too. Only a request whose ports the backend seeded gets them:
// a caller that sends additional_ports, like the console, owns its routes.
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
