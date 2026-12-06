package platform

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type serviceOption struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Runtime      string `json:"runtime"`
	RuntimeLabel string `json:"runtime_label"`
	Endpoint     string `json:"endpoint"`
	State        string `json:"state"`
}

// Read-only choice discovery; this route intentionally creates no activity.
func (p *Platform) serviceOptions(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	q := e.Request.URL.Query()
	network, err := e.App.FindRecordById("networks", q.Get("network"))
	if err != nil || network.GetString("namespace") != ns.Id {
		return e.BadRequestError("Pass network, the ID of a private network in this namespace. List them with networks list.", nil)
	}
	runtime := q.Get("runtime")
	if !api.RPCServiceRuntimeValid(runtime) || len(q.Get("search")) > 100 {
		return e.BadRequestError("Invalid service filter.", nil)
	}
	page := 1
	if raw := q.Get("page"); raw != "" {
		page, err = strconv.Atoi(raw)
		if err != nil || page < 1 || page > 10000 {
			return e.BadRequestError("Invalid page.", nil)
		}
	}
	filter := "namespace={:ns} && network={:net} && (type='web' || type='private') && port>0 && port<=65535 && id!={:exclude}"
	params := dbx.Params{"ns": ns.Id, "net": network.Id, "exclude": q.Get("exclude")}
	if runtime != "" {
		filter += " && runtime.name={:runtime}"
		params["runtime"] = runtime
	}
	if search := q.Get("search"); search != "" {
		filter += " && name~{:search}"
		params["search"] = search
	}
	rows, err := e.App.FindRecordsByFilter("services", filter, "name,id", 51, (page-1)*50, params)
	if err != nil {
		return e.InternalServerError("Service choices could not be loaded.", nil)
	}
	more := len(rows) > 50
	if more {
		rows = rows[:50]
	}
	items := make([]serviceOption, 0, len(rows))
	for _, s := range rows {
		// The label names what the service runs: a saved runtime change waits for its deploy.
		rt, err := e.App.FindRecordById("runtimes", deployedRuntimeID(e.App, s))
		if err != nil {
			continue
		}
		endpoint := fmt.Sprintf("%s.%s.internal:%d", s.GetString("name"), network.GetString("name"), s.GetInt("port"))
		if !api.RPCServiceEndpointValid(endpoint) {
			continue
		}
		items = append(items, serviceOption{s.Id, s.GetString("name"), rt.GetString("name"), rt.GetString("display_name"), endpoint, s.GetString("desired_state")})
	}
	// A prefilled choice may lie outside this page/search. Resolve it separately.
	var selected *serviceOption
	if endpoint := q.Get("selected"); api.RPCServiceEndpointValid(endpoint) {
		host, port, _ := net.SplitHostPort(endpoint)
		suffix := "." + network.GetString("name") + ".internal"
		if strings.HasSuffix(host, suffix) {
			selectedFilter := "namespace={:ns} && network={:net} && (type='web' || type='private') && id!={:exclude} && name={:selected_name} && port={:selected_port}"
			selectedParams := dbx.Params{"ns": ns.Id, "net": network.Id, "exclude": q.Get("exclude"), "selected_name": strings.TrimSuffix(host, suffix), "selected_port": port}
			if runtime != "" {
				selectedFilter += " && runtime.name={:runtime}"
				selectedParams["runtime"] = runtime
			}
			if row, err := e.App.FindFirstRecordByFilter("services", selectedFilter, selectedParams); err == nil {
				if rt, err := e.App.FindRecordById("runtimes", row.GetString("runtime")); err == nil {
					selected = &serviceOption{row.Id, row.GetString("name"), rt.GetString("name"), rt.GetString("display_name"), endpoint, row.GetString("desired_state")}
				}
			}
		}
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(200, map[string]any{"items": items, "page": page, "has_more": more, "selected": selected})
}

// Use the source's authoritative namespace/network, not frontend filter arguments.
func serviceEndpointEligible(app core.App, source *core.Record, runtime, endpoint string) bool {
	if !api.RPCServiceEndpointValid(endpoint) || source.GetString("network") == "" {
		return false
	}
	network, err := app.FindRecordById("networks", source.GetString("network"))
	if err != nil || network.GetString("namespace") != source.GetString("namespace") {
		return false
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return false
	}
	suffix := "." + network.GetString("name") + ".internal"
	if !strings.HasSuffix(host, suffix) {
		return false
	}
	name := strings.TrimSuffix(host, suffix)
	filter := "namespace={:ns} && network={:net} && name={:name} && port={:port} && (type='web' || type='private') && id!={:source}"
	params := dbx.Params{"ns": source.GetString("namespace"), "net": network.Id, "name": name, "port": port, "source": source.Id}
	if runtime != "" {
		filter += " && runtime.name={:runtime}"
		params["runtime"] = runtime
	}
	_, err = app.FindFirstRecordByFilter("services", filter, params)
	return err == nil
}

func validateRPCServices(app core.App, source *core.Record, fields map[string]*api.RPCField, values map[string]any) error {
	for key, f := range fields {
		if f.Type != "service" {
			continue
		}
		value := values[key]
		if value == nil || value == "" {
			if !f.Required {
				continue
			}
		}
		endpoint, ok := value.(string)
		if !ok || !api.RPCServiceEndpointValid(endpoint) {
			return apis.NewBadRequestError("Choose a service or enter a valid host:port endpoint for "+key+".", nil)
		}
		if !serviceEndpointEligible(app, source, f.Runtime, endpoint) {
			return apis.NewBadRequestError("The service chosen for "+key+" is no longer valid. Reopen the form and pick a service on this private network.", nil)
		}
	}
	return nil
}

func unmetRequiredForService(app core.App, source *core.Record, required map[string]RequiredEnv, have func(string) (string, bool, bool)) string {
	if msg := unmetRequired(required, have); msg != "" {
		return msg
	}
	for key, spec := range required {
		if spec.Type != "service" {
			continue
		}
		value, secret, ok := have(key)
		if !ok || secret || !api.RPCServiceEndpointValid(value) {
			return "Choose a service or enter a valid host:port endpoint for " + key + "."
		}
	}
	return ""
}
