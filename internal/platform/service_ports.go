package platform

import (
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Slot zero is primary. Additional slots never shift when another slot is removed.
type additionalPort struct {
	Slot  int    `json:"slot"`
	Port  int    `json:"port"`
	Label string `json:"label,omitempty"`
}

func additionalPorts(r *core.Record) []additionalPort {
	var ports []additionalPort
	_ = decodeField(r, "additional_ports", &ports)
	return ports
}

func configuredPort(r *core.Record, slot int) int {
	if slot == 0 {
		return r.GetInt("port")
	}
	for _, p := range additionalPorts(r) {
		if p.Slot == slot {
			return p.Port
		}
	}
	return 0
}

func additionalPortNumbers(r *core.Record) []int {
	var ports []int
	for _, p := range additionalPorts(r) {
		ports = append(ports, p.Port)
	}
	return ports
}

func defaultServicePort(app core.App, r *core.Record) int {
	if runtime, err := app.FindRecordById("runtimes", r.GetString("runtime")); err == nil {
		// An application's port is its own. Any runtime may declare the port a
		// new service starts on, as the console prefills it.
		if runtime.GetBool("application") {
			return runtime.GetInt("default_port")
		}
		if port := runtime.GetInt("default_port"); port > 0 && hasPort(r.GetString("type")) {
			return port
		}
	}
	if r.GetString("type") == "web" {
		return 3000
	}
	return 0
}

func requireServicePortAdmin(e *core.RecordRequestEvent) error {
	r := e.Record
	port := r.GetInt("port")
	ports := additionalPorts(r)
	changed := false
	if r.IsNew() {
		// Ports the backend seeded from the runtime defaults are not the caller's.
		changed = (len(ports) > 0 && !runtimeDefaultsSeeded(e)) || (port != 0 && port != defaultServicePort(e.App, r))
	} else {
		before := r.Original()
		changed = port != before.GetInt("port") || !slices.Equal(ports, additionalPorts(before))
	}
	if !changed || e.HasSuperuserAuth() {
		return nil
	}
	ns, err := e.App.FindRecordById("namespaces", r.GetString("namespace"))
	if err != nil || e.Auth == nil || !canAccess(e.App, e.Auth, ns, "admins") {
		return e.ForbiddenError("Only namespace administrators can configure service ports.", nil)
	}
	return nil
}

func validateServicePorts(app core.App, r *core.Record) error {
	fail := func(field, msg string) error {
		return validation.Errors{field: validation.NewError("validation_ports", msg)}
	}
	if hasPort(r.GetString("type")) && (r.GetInt("port") < 1 || r.GetInt("port") > 65535) {
		return fail("port", "Use a primary port between 1 and 65535.")
	}
	var ports []additionalPort
	if err := decodeField(r, "additional_ports", &ports); err != nil {
		return fail("additional_ports", "Enter a list of additional ports.")
	}
	if len(ports) > 9 {
		return fail("additional_ports", "A service can have up to nine additional ports.")
	}
	if len(ports) > 0 && r.GetString("type") != "web" {
		return fail("additional_ports", "Only public web services have additional ports.")
	}
	slots := map[int]bool{}
	numbers := map[int]bool{r.GetInt("port"): true}
	for i := range ports {
		p := &ports[i]
		p.Label = strings.TrimSpace(p.Label)
		if p.Slot < 1 || p.Slot > 9 || slots[p.Slot] {
			return fail("additional_ports", "Each additional port needs a unique slot from 1 to 9.")
		}
		if p.Port < 1 || p.Port > 65535 || numbers[p.Port] {
			return fail("additional_ports", "Use unique port numbers between 1 and 65535, different from the primary port.")
		}
		if utf8.RuneCountInString(p.Label) > 64 {
			return fail("additional_ports", "Port labels can have up to 64 characters.")
		}
		slots[p.Slot], numbers[p.Port] = true, true
	}
	slices.SortFunc(ports, func(a, b additionalPort) int { return a.Slot - b.Slot })
	r.Set("additional_ports", ports)
	if !r.IsNew() {
		routes, err := app.FindAllRecords("service_routes", dbx.HashExp{"target": r.Id})
		if err != nil {
			return err
		}
		for _, route := range routes {
			if r.GetString("type") != "web" || configuredPort(r, route.GetInt("target_port")) == 0 {
				return fail("additional_ports", fmt.Sprintf("Remove the route for %s before removing its destination port.", route.GetString("path")))
			}
		}
	}
	return nil
}

// Labels do not affect the process or its build; numbers and slot identities do.
func samePortNumbers(a, b *core.Record) bool {
	if a.GetInt("port") != b.GetInt("port") {
		return false
	}
	for slot := 1; slot <= 9; slot++ {
		if configuredPort(a, slot) != configuredPort(b, slot) {
			return false
		}
	}
	return true
}
