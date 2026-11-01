package platform

import (
	"net/url"
	"slices"
	"strings"

	"github.com/pocketbase/dbx"
	validation "github.com/pocketbase/ozzo-validation/v4"
	"github.com/pocketbase/pocketbase/core"
)

func (p *Platform) bindServices() {
	p.app.OnRecordCreate("services").BindFunc(func(e *core.RecordEvent) error {
		setDefault(e.Record, "ref", "main")
		setDefault(e.Record, "desired_state", "running")
		if e.Record.GetInt("cell_count") == 0 {
			e.Record.Set("cell_count", 1)
		}
		// A web service listens on a port; a worker has none.
		if e.Record.GetString("type") == "web" && e.Record.GetInt("port") == 0 {
			e.Record.Set("port", 3000)
		}
		if e.Record.GetString("type") != "web" {
			e.Record.Set("port", 0)
		}
		return e.Next()
	})

	// The current release and env version are written by the backend, never by users.
	p.app.OnRecordCreateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		for _, f := range backendFields {
			e.Record.Set(f, nil)
		}
		return e.Next()
	})
	p.app.OnRecordUpdateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		for _, f := range backendFields {
			e.Record.Set(f, e.Record.Original().Get(f))
		}
		return e.Next()
	})

	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		if !r.IsNew() && r.Original().GetString("namespace") != r.GetString("namespace") {
			return validation.Errors{"namespace": validation.NewError("validation_immutable", "A service can't change namespace yet.")}
		}
		if !validRepoURL(r.GetString("repo_url")) {
			return validation.Errors{"repo_url": validation.NewError("validation_repo_url", "Must be an https:// git URL.")}
		}
		if r.GetString("type") == "web" && r.GetInt("port") == 0 {
			return validation.Errors{"port": validation.NewError("validation_required", "A web service needs a port.")}
		}
		if r.GetString("type") != "web" && r.GetInt("port") != 0 {
			return validation.Errors{"port": validation.NewError("validation_no_port", "Only web services have a port.")}
		}
		if r.GetString("type") == "cron" && r.GetString("cron_schedule") == "" {
			return validation.Errors{"cron_schedule": validation.NewError("validation_required", "Cron services need a schedule.")}
		}

		if id := r.GetString("network"); id != "" {
			network, err := e.App.FindRecordById("networks", id)
			if err != nil || network.GetString("namespace") != r.GetString("namespace") {
				return validation.Errors{"network": validation.NewError("validation_network", "Pick a network in this service's namespace.")}
			}
		}

		// A service with a volume runs one cell, on its volumes' model.
		if !r.IsNew() {
			if n, _ := countWhere(e.App, "volumes", dbx.HashExp{"service": r.Id, "desired_state": "present"}); n > 0 {
				if r.GetInt("cell_count") > 1 {
					return validation.Errors{"cell_count": validation.NewError("validation_cells", "A service with a volume runs one cell. Detach its volumes to scale out.")}
				}
				if r.GetString("tier") != r.Original().GetString("tier") {
					if newTier, err := e.App.FindRecordById("tiers", r.GetString("tier")); err == nil {
						if oldTier, err := e.App.FindRecordById("tiers", r.Original().GetString("tier")); err == nil && newTier.GetString("pool") != oldTier.GetString("pool") {
							return validation.Errors{"tier": validation.NewError("validation_model", "This service's volumes live on its current model. Pick a tier of that model.")}
						}
					}
				}
			}
		}

		tier, err := e.App.FindRecordById("tiers", r.GetString("tier"))
		if err != nil || !tier.GetBool("enabled") {
			return validation.Errors{"tier": validation.NewError("validation_unavailable", "This tier isn't available.")}
		}
		runtime, err := e.App.FindRecordById("runtimes", r.GetString("runtime"))
		if err != nil || !runtime.GetBool("enabled") {
			return validation.Errors{"runtime": validation.NewError("validation_unavailable", "This runtime isn't available.")}
		}
		// The runtime must be built for the pool the tier runs on.
		if !slices.Contains(runtime.GetStringSlice("pools"), tier.GetString("pool")) {
			return validation.Errors{"runtime": validation.NewError("validation_pool_mismatch", "This runtime isn't available in the tier's runner pool.")}
		}
		return e.Next()
	})

}

// validRepoURL accepts only https:// git URLs with a host and a repository path.
// Credentials may be embedded (https://user:token@host/repo.git); the runner never
// stores them in the checkout and strips them from anything it reports.
func validRepoURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Opaque != "" {
		return false
	}
	return strings.Trim(u.Path, "/") != "" && u.RawQuery == "" && u.Fragment == ""
}

// Fields on services that only the backend writes.
var backendFields = []string{"release", "env_version"}

func setDefault(r *core.Record, field, value string) {
	if r.GetString(field) == "" {
		r.Set(field, value)
	}
}
