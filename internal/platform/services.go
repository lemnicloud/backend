package platform

import (
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func (p *Platform) bindServices() {
	p.app.OnRecordCreate("services").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("git_provider") == "" {
			e.Record.Set("git_provider", "git")
		}
		if e.Record.GetString("git_provider") != "github" {
			setDefault(e.Record, "ref", "master")
		} else if e.Record.GetRaw("auto_deploy") == nil {
			e.Record.Set("auto_deploy", true)
		}
		setDefault(e.Record, "desired_state", "running")
		if e.Record.GetInt("cell_count") == 0 {
			e.Record.Set("cell_count", 1)
		}
		// A web or private service listens on a port (an application's own default, or 3000);
		// a worker has none.
		if e.Record.GetString("type") == "web" && e.Record.GetInt("port") == 0 {
			e.Record.Set("port", defaultServicePort(e.App, e.Record))
		}
		if !hasPort(e.Record.GetString("type")) {
			e.Record.Set("port", 0)
		}
		// A branch keeps exactly its parent's handlers.
		if e.Record.GetString("parent") == "" {
			if err := attachDefaultEdgeConfigs(e.App, e.Record); err != nil {
				return err
			}
		}
		if err := e.Next(); err != nil {
			return err
		}
		// Routes for runtime-default listeners are created here, after the
		// insert but still inside the activity commit transaction, so the
		// create request handler never wraps the source probe in a transaction.
		if e.Record.GetString("parent") == "" && seededRuntimeDefaults(e.App, e.Record) {
			return createRuntimeDefaultRoutes(e.App, e.Record)
		}
		return nil
	})

	// The current release and env version are written by the backend, never by users.
	p.app.OnRecordCreateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := requireServicePortAdmin(e); err != nil {
			return err
		}
		info, err := e.RequestInfo()
		if err != nil {
			return err
		}
		if e.Record.GetBool("ondemand") && e.Record.GetInt("cell_count") == 0 {
			if _, explicit := info.Body["cell_count"]; explicit {
				return validation.Errors{"cell_count": validation.NewError("validation_cells", "On-demand requires one configured cell.")}
			}
		}
		for _, f := range backendFields {
			e.Record.Set(f, nil)
		}
		if err := refusePrivateTier(e); err != nil {
			return err
		}
		// A create request without additional_ports accepts the runtime's
		// defaults. An explicit list, including [], is the caller's choice.
		// No transaction here: e.Next() runs the source probe in bindBranches,
		// and the activity commit (bindActivity) starts its short transaction
		// only around the final save, where the record-create hook inserts
		// the default routes.
		if _, supplied := info.Body["additional_ports"]; !supplied {
			seedRuntimeDefaultPorts(e.App, e.Record)
		}
		return e.Next()
	})
	p.app.OnRecordUpdateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := requireServicePortAdmin(e); err != nil {
			return err
		}
		for _, f := range backendFields {
			e.Record.Set(f, e.Record.Original().Get(f))
		}
		if e.Record.GetString("tier") != e.Record.Original().GetString("tier") {
			if err := refusePrivateTier(e); err != nil {
				return err
			}
		}
		return e.Next()
	})

	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		r := e.Record
		if err := loadSealedFields(e.App, r); err != nil {
			return err
		}
		if _, err := serviceTrafficPolicy(e.App, r, false); err != nil {
			return validation.Errors{"edge_configs": validation.NewError("validation_traffic", err.Error())}
		}
		setDefault(r, "desired_state", "running")
		// An application brings its own command and has no repository; its port defaults to
		// the application's, and whether that port is private is the application's call.
		runtime, err := e.App.FindRecordById("runtimes", r.GetString("runtime"))
		isApp := err == nil && runtime.GetBool("application")
		if isApp {
			r.Set("entrypoint", runtime.GetString("entrypoint"))
			for _, f := range []string{"repo_url", "ref", "root_dir", "build_script", "source_filename", "source_code", "target_binary", "git_provider", "git_installation", "git_repo_id", "git_repo", "git_default_branch"} {
				r.Set(f, "")
			}
			r.Set("compiled", false)
			r.Set("auto_deploy", false)
			if r.GetInt("port") == 0 {
				r.Set("port", runtime.GetInt("default_port"))
			}
			switch {
			case r.GetInt("port") == 0:
				r.Set("type", "worker")
			case runtime.GetBool("private"):
				r.Set("type", "private")
			default:
				r.Set("type", "web")
			}
		}
		if !r.IsNew() && r.Original().GetString("namespace") != r.GetString("namespace") {
			return validation.Errors{"namespace": validation.NewError("validation_immutable", "A service can't change namespace yet.")}
		}
		// A service can move to another runtime. What a new service is checked for
		// against its runtime is checked against the new one below; checkRuntimeChange
		// covers the rest.
		if !r.IsNew() && fieldsChanged(r, "runtime") {
			if err := checkRuntimeChange(e.App, r, runtime); err != nil {
				return err
			}
		}
		if len(r.GetString("repo_url")) > 2048 {
			return validation.Errors{"repo_url": validation.NewError("validation_max_text_constraint", "Must be at most 2048 characters.")}
		}
		if len(r.GetString("source_code")) > maxEditorSourceBytes {
			return validation.Errors{"source_code": validation.NewError("validation_max_text_constraint", "Must be at most 512 KB.")}
		}
		if !isApp {
			editor := r.GetString("source_filename") != "" || r.GetString("source_code") != ""
			switch {
			case editor && r.GetString("repo_url") != "":
				return validation.Errors{"repo_url": validation.NewError("validation_source", "Choose either a repository or the code editor.")}
			case editor && !validSourceFilename(r.GetString("source_filename")):
				return validation.Errors{"source_filename": validation.NewError("validation_source_filename", "Use a single filename with letters, digits, dots, dashes or underscores.")}
			case editor && r.GetString("source_code") == "":
				return validation.Errors{"source_code": validation.NewError("validation_required", "Add some code to deploy.")}
			case !editor && repoURLCredentials(r.GetString("repo_url")):
				return validation.Errors{"repo_url": validation.NewError("validation_repo_url", "Take the username and password out of the URL, and add them as a Git over HTTPS secret.")}
			case !editor && repoURLKind(r.GetString("repo_url")) == "":
				return validation.Errors{"repo_url": validation.NewError("validation_repo_url", "Use an https:// or SSH Git URL with a public host name.")}
			}
		}
		if !isApp {
			if gitProviderOf(r) == "github" {
				for _, f := range []string{"git_installation", "git_repo_id", "git_repo"} {
					if strings.TrimSpace(r.GetString(f)) == "" {
						return validation.Errors{"git_repo_id": validation.NewError("validation_required", "Choose a GitHub repository.")}
					}
				}
				r.Set("git_secret", "")
			} else {
				for _, f := range []string{"git_installation", "git_repo_id", "git_repo", "git_default_branch"} {
					r.Set(f, "")
				}
				r.Set("auto_deploy", false)
			}
		}
		if msg := gitSecretProblem(e.App, r, isApp); msg != "" {
			return validation.Errors{"git_secret": validation.NewError("validation_git_secret", msg)}
		}
		if !isApp && r.GetString("type") == "private" {
			return validation.Errors{"type": validation.NewError("validation_private", "Only applications run as private services.")}
		}
		if hasPort(r.GetString("type")) && r.GetInt("port") == 0 {
			return validation.Errors{"port": validation.NewError("validation_required", "This service needs a port.")}
		}
		if !hasPort(r.GetString("type")) && r.GetInt("port") != 0 {
			return validation.Errors{"port": validation.NewError("validation_no_port", "Only web and private services have a port.")}
		}

		if err := validateServicePorts(e.App, r); err != nil {
			return err
		}

		var network *core.Record
		if id := r.GetString("network"); id != "" {
			network, err = e.App.FindRecordById("networks", id)
			if err != nil || network.GetString("namespace") != r.GetString("namespace") {
				return validation.Errors{"network": validation.NewError("validation_network", "Pick a network in this service's namespace.")}
			}
		}

		// A service with a volume runs at most one cell, on its volumes' model.
		if !r.IsNew() {
			if n, _ := e.App.CountRecords("volumes", dbx.HashExp{"service": r.Id, "desired_state": "present"}); n > 0 {
				if r.GetInt("cell_count") > 1 {
					return validation.Errors{"cell_count": validation.NewError("validation_cells", "A service with a volume runs at most one cell. Detach its volumes to scale out.")}
				}
				if r.GetString("tier") != r.Original().GetString("tier") {
					if newTier, err := e.App.FindRecordById("tiers", r.GetString("tier")); err == nil {
						if oldTier, err := e.App.FindRecordById("tiers", r.Original().GetString("tier")); err == nil && tierPool(e.App, newTier) != tierPool(e.App, oldTier) {
							return validation.Errors{"tier": validation.NewError("validation_model", "This service's volumes stay on the machines it runs on now. Pick a tier in a group on the same machines.")}
						}
					}
				}
			}
		}

		tier, err := e.App.FindRecordById("tiers", r.GetString("tier"))
		if err != nil || !tier.GetBool("enabled") {
			return validation.Errors{"tier": validation.NewError("validation_unavailable", "This tier isn't available.")}
		}
		// A service runs in its tier's region; a new one, or one moving, needs an enabled region.
		region := findRegion(e.App, tierRegionID(e.App, tier.Id))
		if region == nil || ((r.IsNew() || fieldsChanged(r, "tier")) && !region.GetBool("enabled")) {
			return validation.Errors{"tier": validation.NewError("validation_unavailable", "This tier's region isn't available.")}
		}
		// Its network must be in the same region. A network made before regions has none yet,
		// and takes this service's when it's saved (see bindServiceNetworkRegion).
		if network != nil && network.GetString("region") != "" && network.GetString("region") != region.Id {
			other := findRegion(e.App, network.GetString("region"))
			return validation.Errors{"network": validation.NewError("validation_network_region",
				"Network "+network.GetString("name")+" is in "+recordString(other, "display_name")+", and this service runs in "+region.GetString("display_name")+". Pick a network in the service's region.")}
		}
		runtime, err = e.App.FindRecordById("runtimes", r.GetString("runtime"))
		if err != nil || !runtime.GetBool("enabled") || runtime.GetBool("base") {
			return validation.Errors{"runtime": validation.NewError("validation_unavailable", "This runtime isn't available.")}
		}
		if r.GetBool("ondemand") {
			// Turning On-demand on, or moving to another runtime, needs a runtime that
			// supports it.
			needsSupport := r.IsNew() || !r.Original().GetBool("ondemand") || fieldsChanged(r, "runtime")
			if r.GetString("type") != "web" || (needsSupport && !runtime.GetBool("ondemand")) {
				return validation.Errors{"ondemand": validation.NewError("validation_ondemand", "On-demand requires an eligible public web service.")}
			}
			if r.GetInt("cell_count") != 1 {
				return validation.Errors{"cell_count": validation.NewError("validation_cells", "On-demand requires one configured cell.")}
			}
		}
		if !r.GetBool("ondemand") || r.GetString("desired_state") != "running" {
			r.Set("waking_since", nil)
		}
		// The runtime must be built for the pool the tier runs on.
		if !slices.Contains(runtime.GetStringSlice("pools"), tierPool(e.App, tier)) {
			return validation.Errors{"runtime": validation.NewError("validation_pool_mismatch", "This runtime isn't available in the tier's runner pool.")}
		}
		if msg := belowRuntimeMinimum(runtime, tier); msg != "" {
			return validation.Errors{"tier": validation.NewError("validation_minimum", msg)}
		}
		if err := checkServiceLimits(e.App, r); err != nil {
			return err
		}
		if err := checkServiceCredits(e.App, r); err != nil {
			return err
		}
		if err := applyCompiled(e.App, r); err != nil {
			return err
		}
		if !r.IsNew() && r.GetInt("cell_count") > r.Original().GetInt("cell_count") {
			size, err := serviceEnvSize(e.App, r.Id)
			if err != nil {
				return err
			}
			if msg := envLoadProblem(e.App, r, size, r.GetInt("cell_count")); msg != "" {
				return validation.Errors{"cell_count": validation.NewError("validation_env_load", msg)}
			}
		}
		return e.Next()
	})

}

var sourceFilenamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func validSourceFilename(s string) bool {
	return s != "." && s != ".." && s != ".git" && sourceFilenamePattern.MatchString(s)
}

// validRepoURL accepts only https:// git URLs with a host and a repository path.
// Credentials may be embedded (https://user:token@host/repo.git); the runner never
// stores them in the checkout and strips them from anything it reports.
// validRepoURL reports whether s is a repository URL a runner can fetch.
func validRepoURL(s string) bool {
	return repoURLKind(s) != ""
}

// gitSecretProblem says what's wrong with a service's Git secret, or "". It belongs to the
// service's namespace, matches how the repository is reached, and SSH can't go without one.
func gitSecretProblem(app core.App, r *core.Record, isApp bool) string {
	repoURL := r.GetString("repo_url")
	kind := repoURLKind(repoURL)
	id := r.GetString("git_secret")
	if isApp || repoURL == "" || kind == "" {
		if id != "" && (isApp || repoURL == "") {
			r.Set("git_secret", "")
		}
		return ""
	}
	if id == "" {
		if kind == repoSSH {
			return "An SSH repository needs a Git over SSH secret."
		}
		return ""
	}
	secret, err := app.FindRecordById("secrets", id)
	if err != nil || secret.GetString("namespace") != r.GetString("namespace") {
		return "Choose a secret in this namespace."
	}
	if secret.GetString("kind") != secretKindFor(kind) {
		if kind == repoSSH {
			return "An SSH repository needs a Git over SSH secret."
		}
		return "An https:// repository needs a Git over HTTPS secret."
	}
	return ""
}

// publicRepoHost refuses names that can only mean an address, and localhost: the runner fetches
// from the host, outside any jail. A name that resolves to a private address still gets through.
func publicRepoHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host) != nil {
		return false
	}
	last := host[strings.LastIndex(host, ".")+1:]
	if strings.HasPrefix(last, "0x") {
		return false
	}
	return strings.TrimFunc(last, func(r rune) bool { return r >= '0' && r <= '9' }) != ""
}

// belowRuntimeMinimum reports when a tier is smaller than the runtime requires.
// A zero minimum means that resource is not limited.
func belowRuntimeMinimum(runtime, tier *core.Record) string {
	minCPU, minMem := runtime.GetFloat("min_cpu"), runtime.GetInt("min_memory_mb")
	shortCPU := minCPU > 0 && tier.GetFloat("cpu")+1e-9 < minCPU
	shortMem := minMem > 0 && tier.GetInt("memory_mb") < minMem
	if !shortCPU && !shortMem {
		return ""
	}
	var parts []string
	if minCPU > 0 {
		parts = append(parts, strconv.FormatFloat(minCPU, 'f', -1, 64)+" CPU")
	}
	if minMem > 0 {
		parts = append(parts, strconv.Itoa(minMem)+" MB")
	}
	return "This runtime needs at least " + strings.Join(parts, " and ") + "."
}

// checkRuntimeChange applies the rules that only matter when a saved service moves to
// another runtime: neither runtime may be an application or one that keeps its data on a
// volume at a fixed path. The rest of the save already checks the new runtime, like it does
// for a new service.
func checkRuntimeChange(app core.App, r, next *core.Record) error {
	// An unknown runtime is reported by the save's own check.
	if next == nil {
		return nil
	}
	if next.GetBool("application") {
		return validation.Errors{"runtime": validation.NewError("validation_immutable", "A service can't change to an application.")}
	}
	current, err := app.FindRecordById("runtimes", r.Original().GetString("runtime"))
	if err == nil && current.GetBool("application") {
		return validation.Errors{"runtime": validation.NewError("validation_immutable", "An application's runtime can't be changed.")}
	}
	// A runtime that keeps its state on a volume at a fixed path (workerd's .wrangler) is
	// chosen when the service is created, with its volume; a service can't move to or from it.
	if err == nil && strings.TrimSpace(current.GetString("required_mount_path")) != "" {
		return validation.Errors{"runtime": validation.NewError("validation_immutable", current.GetString("display_name")+" keeps its data on a volume, so a service on it can't change runtime.")}
	}
	if strings.TrimSpace(next.GetString("required_mount_path")) != "" {
		return validation.Errors{"runtime": validation.NewError("validation_immutable", next.GetString("display_name")+" keeps its data on a volume, so a service can't change to it. Create a new service on it instead.")}
	}
	return nil
}

// deployedRuntimeID is the runtime a service's cells run: its current release's, or the saved
// one before the first deploy. A saved runtime change waits for its deploy.
func deployedRuntimeID(app core.App, svc *core.Record) string {
	if rel, err := app.FindRecordById("releases", svc.GetString("release")); err == nil {
		if id := rel.GetString("runtime"); id != "" {
			return id
		}
	}
	return svc.GetString("runtime")
}

// hasPort reports whether a service type listens on a port: web services publicly, private
// ones only inside their network.
func hasPort(serviceType string) bool {
	return serviceType == "web" || serviceType == "private"
}

// Fields on services that only the backend writes.
// parent is set only by POST /api/services/{id}/branches, and ref_missing_since by checkouts
// and webhooks.
var backendFields = []string{"release", "waking_since", "env_version", "repo_url_sealed", "source_code_sealed", "parent", "ref_missing_since", "build_cache_generation", "git_generation", "git_cloned_generation", "git_runner_generations", "git_reset_error", "git_repo", "git_default_branch", "runtime_update_attempt"}

func setDefault(r *core.Record, field, value string) {
	if r.GetString(field) == "" {
		r.Set(field, value)
	}
}

// refusePrivateTier stops users choosing a tier that isn't public. Operators may, and a
// service already on such a tier keeps it until it changes tier.
func refusePrivateTier(e *core.RecordRequestEvent) error {
	if e.HasSuperuserAuth() || publicTier(e.App, e.Record.GetString("tier")) {
		return nil
	}
	return e.BadRequestError("This tier isn't available.", validation.Errors{"tier": validation.NewError("validation_unavailable", "This tier isn't available.")})
}
