package platform

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"angelcloud/backend/api"
	"angelcloud/backend/internal/skills"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// The runtime fields that change what ends up in the template.
// envs and smoke_tests don't, so changing them never triggers a new build.
var templateFields = []string{"base_packages", "packages", "files", "setup_commands"}

type runtimeFile = api.RuntimeFile

// RequiredEnv is one variable a service on this runtime must set. Secret means the value
// has to be stored as a secret. Immutable means the value is set when the service is
// created and cannot be changed afterwards. Default is the starting value the console
// fills in when the service is created. The user can change it before the first save.
type RequiredEnv struct {
	Type        string `json:"type,omitempty"`
	Runtime     string `json:"runtime,omitempty"`
	Secret      bool   `json:"secret"`
	Immutable   bool   `json:"immutable,omitzero"`
	Description string `json:"description,omitempty"`
	Default     string `json:"default,omitempty"`
}

const (
	requiredEnvDescriptionMax = 200
	// An environment value is at most this long, so a default has to fit in one.
	requiredEnvDefaultMax = 65536
	// Enough for an application that needs a couple of companion services.
	runtimeRequirementMax = 8
	// The service editor has nine additional port slots.
	maxRuntimeDefaultPorts = 9
)

// RuntimeRequirements is advisory metadata for the new-service form. The API does not
// enforce it when a service is created or deployed.
type RuntimeRequirements struct {
	PrivateNetwork bool                        `json:"private_network,omitempty"`
	Services       []RuntimeRequirementService `json:"services,omitempty"`
}

// RuntimeRequirementService names a runtime that should already be on the chosen network.
type RuntimeRequirementService struct {
	Runtime string `json:"runtime"`
}

var (
	freebsdReleasePattern = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)
	serviceUserPattern    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]{0,31}$`)
)

func (p *Platform) bindRuntimes() {
	p.app.OnRecordValidate("runtimes").BindFunc(func(e *core.RecordEvent) error {
		if err := validateRuntime(e.App, e.Record); err != nil {
			return err
		}
		hash, err := definitionHash(e.Record)
		if err != nil {
			return err
		}
		e.Record.Set("definition_hash", hash)
		return e.Next()
	})
	p.app.OnRecordDelete("runtimes").BindFunc(func(e *core.RecordEvent) error {
		if n, _ := e.App.CountRecords("runtimes", dbx.HashExp{"parent": e.Record.Id}); n > 0 {
			return apis.NewBadRequestError("Runtimes are still built on this base.", nil)
		}
		if n, _ := e.App.CountRecords("runtime_versions", dbx.HashExp{"runtime": e.Record.Id}); n > 0 {
			return apis.NewBadRequestError("Retire this runtime's versions before deleting it.", nil)
		}
		return e.Next()
	})

	queue := func(e *core.RecordEvent) error {
		force := e.Record.GetBool("@pbInternal_rebuild")
		if _, err := queueRuntimeVersionsWith(e.App, e.Record, force); err != nil {
			e.App.Logger().Error("queueing runtime versions", "runtime", e.Record.Id, "error", err)
		}
		return e.Next()
	}
	// rebuild is an operator switch. Setting it stores false again and queues a
	// new version even when the definition already has one, like charge_credits.
	p.app.OnRecordUpdate("runtimes").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetBool("rebuild") {
			e.Record.Set("rebuild", false)
			e.Record.Set("@pbInternal_rebuild", true)
		}
		return e.Next()
	})
	// Versions that become unused after the newest build stay until the next day.
	// A new version is queued only when the definition hash changes.
	p.app.Cron().MustAdd("retireRuntimeVersions", "@daily", func() { retireUnusedRuntimeVersions(p.app) })
	p.app.OnRecordAfterCreateSuccess("runtimes").BindFunc(queue)
	p.app.OnRecordAfterUpdateSuccess("runtimes").BindFunc(queue)

	// A runner that's gone never reports its retired templates destroyed.
	p.app.OnRecordAfterDeleteSuccess("runners").BindFunc(func(e *core.RecordEvent) error {
		dropOrphanedRuntimeVersions(e.App)
		return e.Next()
	})
	p.app.OnRecordUpdate("runners").BindFunc(func(e *core.RecordEvent) error {
		before := e.Record.Original().GetString("status")
		if err := e.Next(); err != nil {
			return err
		}
		if e.Record.GetString("status") == "dead" && before != "dead" {
			dropOrphanedRuntimeVersions(e.App)
		}
		return nil
	})
}

func validateRuntime(app core.App, r *core.Record) error {
	if err := validateRuntimeKind(app, r); err != nil {
		return err
	}
	var strs []string
	basePackagesOptional := r.GetString("parent") != ""
	if err := decodeField(r, "base_packages", &strs); err != nil || (!basePackagesOptional && len(strs) == 0) {
		return validation.Errors{"base_packages": validation.NewError("validation_invalid", "Must be a non-empty list of package names.")}
	}
	for _, f := range []string{"packages", "setup_commands", "smoke_tests"} {
		if err := decodeField(r, f, &strs); err != nil {
			return validation.Errors{f: validation.NewError("validation_invalid", "Must be a list of strings.")}
		}
	}
	var files []runtimeFile
	if err := decodeField(r, "files", &files); err != nil {
		return validation.Errors{"files": validation.NewError("validation_invalid", "Must be a list of {path, contents, mode, owner?}.")}
	}
	for i, file := range files {
		if _, _, err := api.ParseRuntimeOwner(file.Owner); err != nil {
			return validation.Errors{"files": validation.NewError("validation_invalid", fmt.Sprintf("File %d owner: %s", i+1, err))}
		}
	}
	var envs map[string]string
	if err := decodeField(r, "envs", &envs); err != nil {
		return validation.Errors{"envs": validation.NewError("validation_invalid", "Must be an object of string values.")}
	}
	required, err := parseRequiredEnvs(r.GetString("required_envs"))
	if err != nil {
		return validation.Errors{"required_envs": validation.NewError("validation_invalid", "Must be an object of {secret, immutable, description, default, type?, runtime?}, for example {\"POSTGRES_PASSWORD\": {\"secret\": true, \"immutable\": true}}.")}
	}
	for key, spec := range required {
		if spec.Type != "" && spec.Type != "service" || spec.Type != "service" && spec.Runtime != "" || !api.RPCServiceRuntimeValid(spec.Runtime) || spec.Type == "service" && (spec.Secret || spec.Default != "") {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", "Invalid service selector configuration for "+key)}
		}
		if msg := checkEnvKey(key); msg != "" {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", msg)}
		}
		if _, fixed := envs[key]; fixed {
			return validation.Errors{"required_envs": validation.NewError("validation_fixed", key+" is already set in envs. A required variable is one the user sets.")}
		}
		if utf8.RuneCountInString(spec.Description) > requiredEnvDescriptionMax {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s description is too long.")}
		}
		if spec.Default != "" && strings.TrimSpace(spec.Default) == "" {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s default is empty.")}
		}
		if utf8.RuneCountInString(spec.Default) > requiredEnvDefaultMax {
			return validation.Errors{"required_envs": validation.NewError("validation_invalid", key+"'s default is too long.")}
		}
	}
	requirements, err := parseRuntimeRequirements(r.GetString("requirements"))
	if err != nil || !runtimeRequirementsValid(requirements) {
		return validation.Errors{"requirements": validation.NewError("validation_invalid", "Must be an object with private_network and optional services. Each service names one runtime. Service requirements need a private network.")}
	}
	if _, err := parseDefaultAdditionalPorts(r.GetString("default_additional_ports"), r.GetInt("default_port")); err != nil {
		return validation.Errors{"default_additional_ports": validation.NewError("validation_invalid", "Invalid additional port: "+err.Error()+".")}
	}
	if !requirementActive(requirements) && !fieldBlank(r, "requirements") {
		r.Set("requirements", nil)
	}
	if rpc := r.GetString("rpc"); rpc != "" && (!shellPath(rpc) || r.GetBool("base")) {
		return validation.Errors{"rpc": validation.NewError("validation_invalid", "Use an absolute RPC executable path on a child runtime.")}
	}
	if shell := strings.TrimSpace(r.GetString("shell")); shell != "" && !shellPath(shell) {
		return validation.Errors{"shell": validation.NewError("validation_invalid", "Must be an absolute path, for example /bin/sh.")}
	}
	exampleFilename, exampleCode := r.GetString("example_source_filename"), r.GetString("example_source_code")
	if exampleFilename != "" || exampleCode != "" {
		if !validSourceFilename(exampleFilename) {
			return validation.Errors{"example_source_filename": validation.NewError("validation_invalid", "Use a single filename with letters, digits, dots, dashes or underscores.")}
		}
		if exampleCode == "" {
			return validation.Errors{"example_source_code": validation.NewError("validation_required", "Add example code for the editor.")}
		}
	}
	if name := strings.TrimSpace(r.GetString("client_ip_header")); name != "" {
		if !clientIPHeaderValid(name) {
			return validation.Errors{"client_ip_header": validation.NewError("validation_invalid", "Use an HTTP header name such as CF-Connecting-IP, not one kproxy or HTTP itself controls.")}
		}
		r.Set("client_ip_header", name)
	}
	if raw := strings.TrimSpace(r.GetString("required_mount_path")); raw != "" {
		cleaned, msg := cleanMountPath(raw)
		if msg != "" {
			return validation.Errors{"required_mount_path": validation.NewError("validation_invalid", "Must be a path under /srv, for example data.")}
		}
		r.Set("required_mount_path", cleaned)
	}
	if raw := strings.TrimSpace(r.GetString("skill")); raw == "" {
		if r.GetString("skill") != "" {
			r.Set("skill", "")
		}
	} else if _, err := skills.ParseRuntimeSkill(r.GetString("name"), raw); err != nil {
		return validation.Errors{"skill": validation.NewError("validation_invalid", "Must be a SKILL.md whose name is "+skills.RuntimeSkillName(r.GetString("name"))+".")}
	}
	return nil
}

// validateRuntimeKind checks bases, children, and the service account name.
// A base is FreeBSD, its ports packages, its files, and an optional login for UID 1000. A child clones a base.
func validateRuntimeKind(app core.App, r *core.Record) error {
	if !r.IsNew() && r.GetBool("base") != r.Original().GetBool("base") {
		return validation.Errors{"base": validation.NewError("validation_immutable", "A runtime is a base from the start, or not at all.")}
	}
	if user := r.GetString("service_user"); user != "" && (user == "root" || !serviceUserPattern.MatchString(user)) {
		msg := "Use a login name like svc or postgres."
		if user == "root" {
			msg = "The service account can't be root."
		}
		return validation.Errors{"service_user": validation.NewError("validation_invalid", msg)}
	}
	release := r.GetString("freebsd_release")
	if release != "" && !freebsdReleasePattern.MatchString(release) {
		return validation.Errors{"freebsd_release": validation.NewError("validation_invalid", "Use a FreeBSD release like 15.1.")}
	}
	isBase := r.GetBool("base")
	parentID := r.GetString("parent")
	switch {
	case isBase && parentID != "":
		return validation.Errors{"parent": validation.NewError("validation_invalid", "A base has no parent.")}
	case isBase && release == "":
		return validation.Errors{"freebsd_release": validation.NewError("validation_required", "A base needs a FreeBSD release, for example 15.1.")}
	case !isBase && release != "":
		return validation.Errors{"freebsd_release": validation.NewError("validation_invalid", "Set base to install a FreeBSD release.")}
	case parentID != "" && release != "":
		return validation.Errors{"freebsd_release": validation.NewError("validation_invalid", "A child takes its FreeBSD release from its base.")}
	}
	if isBase {
		if field := baseExtraField(r); field != "" {
			return validation.Errors{field: validation.NewError("validation_invalid", "A base is the FreeBSD userland, its files, and the service account. Leave this empty.")}
		}
		if !r.GetBool("enabled") && r.Id != "" {
			if n, _ := app.CountRecords("runtimes", dbx.HashExp{"parent": r.Id}); n > 0 {
				return validation.Errors{"enabled": validation.NewError("validation_invalid", "Runtimes are still built on this base.")}
			}
		}
		if r.Id != "" {
			children, err := app.FindAllRecords("runtimes", dbx.HashExp{"parent": r.Id})
			if err != nil {
				return err
			}
			pools := r.GetStringSlice("pools")
			for _, child := range children {
				for _, pool := range child.GetStringSlice("pools") {
					if !slices.Contains(pools, pool) {
						return validation.Errors{"pools": validation.NewError("validation_pool", "A runtime on this base still uses that pool.")}
					}
				}
			}
		}
		return nil
	}
	if parentID == "" {
		return nil
	}
	parent, err := app.FindRecordById("runtimes", parentID)
	if err != nil || !parent.GetBool("base") {
		return validation.Errors{"parent": validation.NewError("validation_parent", "Only a base can be a parent.")}
	}
	if !parent.GetBool("enabled") {
		return validation.Errors{"parent": validation.NewError("validation_parent", "This base is disabled. Enable it before building runtimes on it.")}
	}
	parentPools := parent.GetStringSlice("pools")
	for _, pool := range r.GetStringSlice("pools") {
		if !slices.Contains(parentPools, pool) {
			return validation.Errors{"pools": validation.NewError("validation_pool", "This runtime uses a pool the base isn't built for.")}
		}
	}
	return nil
}

// baseExtraField is the first field a base is not allowed to set.
func baseExtraField(r *core.Record) string {
	for _, f := range []string{
		"setup_commands", "smoke_tests", "envs", "required_envs", "requirements",
	} {
		if !fieldBlank(r, f) {
			return f
		}
	}
	for _, f := range []string{
		"display_name", "description", "icon", "example_entrypoint", "example_source_filename",
		"example_source_code", "example_build_script", "example_entrypoint_editor", "shell",
		"target_binary_example", "target_binary_example_editor",
		"entrypoint", "required_mount_path", "env_reference", "skill", "client_ip_header",
	} {
		if strings.TrimSpace(r.GetString(f)) != "" {
			return f
		}
	}
	if r.GetBool("ondemand") {
		return "ondemand"
	}
	if r.GetBool("compiled_default") {
		return "compiled_default"
	}
	if r.GetBool("example_build_script_prefill") {
		return "example_build_script_prefill"
	}
	if r.GetBool("application") {
		return "application"
	}
	if r.GetBool("private") {
		return "private"
	}
	if r.GetInt("sort_order") != 0 || r.GetInt("default_port") != 0 || r.GetInt("min_memory_mb") != 0 || r.GetFloat("min_cpu") != 0 {
		if r.GetInt("sort_order") != 0 {
			return "sort_order"
		}
		if r.GetInt("default_port") != 0 {
			return "default_port"
		}
		if r.GetFloat("min_cpu") != 0 {
			return "min_cpu"
		}
		return "min_memory_mb"
	}
	return ""
}

func fieldBlank(r *core.Record, name string) bool {
	raw := strings.TrimSpace(r.GetString(name))
	return raw == "" || raw == "null" || raw == "[]" || raw == "{}"
}

func requirementActive(req *RuntimeRequirements) bool {
	return req != nil && (req.PrivateNetwork || len(req.Services) > 0)
}

func runtimeRequirementsValid(req *RuntimeRequirements) bool {
	if req == nil {
		return true
	}
	if len(req.Services) > runtimeRequirementMax {
		return false
	}
	if len(req.Services) > 0 && !req.PrivateNetwork {
		return false
	}
	seen := map[string]bool{}
	for _, svc := range req.Services {
		if svc.Runtime == "" || !api.RPCServiceRuntimeValid(svc.Runtime) || seen[svc.Runtime] {
			return false
		}
		seen[svc.Runtime] = true
	}
	return true
}

// parseDefaultAdditionalPorts reads the extra listeners a runtime offers to new
// services. A listener's position in the array is its slot, starting at 1; the
// routes nested under it point at that slot. Paths are normalized and checked
// against the same rules as service routes.
func parseDefaultAdditionalPorts(raw string, primary int) ([]RuntimeAdditionalPort, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out []RuntimeAdditionalPort
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	if len(out) > maxRuntimeDefaultPorts {
		return nil, fmt.Errorf("at most %d additional ports", maxRuntimeDefaultPorts)
	}
	used := map[int]bool{}
	if primary > 0 {
		used[primary] = true
	}
	routes := 0
	seen := map[string]bool{}
	for i := range out {
		spec := out[i]
		if spec.Port < 1 || spec.Port > 65535 {
			return nil, fmt.Errorf("slot %d: the port must be between 1 and 65535", i+1)
		}
		if used[spec.Port] {
			return nil, fmt.Errorf("slot %d: port %d is already used", i+1, spec.Port)
		}
		used[spec.Port] = true
		if utf8.RuneCountInString(spec.Label) > 64 {
			return nil, fmt.Errorf("slot %d: the label is too long", i+1)
		}
		for j := range out[i].Routes {
			route := &out[i].Routes[j]
			path, err := normalizeRoutePath(route.Path, route.Exact)
			if err != nil {
				return nil, fmt.Errorf("slot %d: %w", i+1, err)
			}
			route.Path = path
			key := fmt.Sprintf("%s:%t", strings.ToLower(path), route.Exact)
			if seen[key] {
				return nil, fmt.Errorf("slot %d: %s already has a default route", i+1, path)
			}
			seen[key] = true
			routes++
			if routes > maxServiceRoutes {
				return nil, fmt.Errorf("at most %d default routes", maxServiceRoutes)
			}
		}
	}
	return out, nil
}

// parseRuntimeRequirements reads a runtime's requirements. An empty field means none.
// Unknown keys are refused, so a typo is not silently ignored.
func parseRuntimeRequirements(raw string) (*RuntimeRequirements, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out RuntimeRequirements
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return &out, nil
}

// parseRequiredEnvs reads a runtime's required_envs. An empty field means none.
// Unknown keys inside an entry are refused, so a typo isn't silently ignored.
func parseRequiredEnvs(raw string) (map[string]RequiredEnv, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	var out map[string]RequiredEnv
	if err := dec.Decode(&out); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, fmt.Errorf("trailing data")
	}
	return out, nil
}

// decodeField decodes a JSON field into dst; an empty field leaves dst at its zero value.
func decodeField(r *core.Record, field string, dst any) error {
	raw := r.GetString(field)
	if raw == "" || raw == "null" {
		return nil
	}
	return json.Unmarshal([]byte(raw), dst)
}

func definitionHash(r *core.Record) (string, error) {
	def := map[string]any{}
	for _, f := range templateFields {
		var v any
		if err := decodeField(r, f, &v); err != nil {
			return "", err
		}
		def[f] = v
	}
	// Empty parent and release match a runtime from before those fields existed.
	// svc is the default login, so naming it does not rebuild.
	if parent := r.GetString("parent"); parent != "" {
		def["parent"] = parent
	}
	if release := r.GetString("freebsd_release"); release != "" {
		def["freebsd_release"] = release
	}
	if user := r.GetString("service_user"); user != "" && user != "svc" {
		def["service_user"] = user
	}
	if rpc := r.GetString("rpc"); rpc != "" {
		def["rpc"] = rpc
	}
	if version := r.GetString("version"); version != "" {
		def["version"] = version
	}
	// encoding/json sorts map keys, so this is canonical.
	b, err := json.Marshal(def)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// releaseEntrypoint is the command a release runs. An application takes it from its runtime
// record, so a runtime change reaches the next release; other services keep their configured
// entrypoint.
func releaseEntrypoint(app core.App, svc *core.Record, fallback string) string {
	rt, err := app.FindRecordById("runtimes", svc.GetString("runtime"))
	if err != nil || !rt.GetBool("application") {
		return fallback
	}
	return rt.GetString("entrypoint")
}

// queueRuntimeVersions makes sure every pool of an enabled runtime has a version
// matching the current definition, queueing one where it doesn't. A pool that
// already has a matching version queued, building, or ready is left alone.
// The count is how many versions were queued.
func queueRuntimeVersions(app core.App, runtime *core.Record) (int, error) {
	return queueRuntimeVersionsWith(app, runtime, false)
}

// queueRuntimeVersionsWith queues a fresh version when force is set even if a
// ready version already matches the definition. A version of the same definition
// that is still queued or building is left alone, so a repeated rebuild does not
// build twice.
func queueRuntimeVersionsWith(app core.App, runtime *core.Record, force bool) (int, error) {
	if !runtime.GetBool("enabled") {
		return 0, nil
	}
	hash := runtime.GetString("definition_hash")
	col, err := app.FindCollectionByNameOrId("runtime_versions")
	if err != nil {
		return 0, err
	}
	queued := 0
	err = app.RunInTransaction(func(txApp core.App) error {
		for _, pool := range runtime.GetStringSlice("pools") {
			existing, err := txApp.FindAllRecords("runtime_versions",
				dbx.HashExp{"runtime": runtime.Id, "pool": pool},
			)
			if err != nil {
				return err
			}
			latest := 0
			current := false
			pending := false
			for _, v := range existing {
				latest = max(latest, v.GetInt("version"))
				status := v.GetString("status")
				if v.GetString("definition_hash") != hash {
					continue
				}
				if status == "queued" || status == "building" {
					pending = true
				}
				if status != "failed" && status != "retired" {
					current = true
				}
			}
			// A rebuild is not repeated while this definition is still building.
			if pending {
				continue
			}
			// A definition change still queues beside an in-progress build of the old one.
			if current && !force {
				continue
			}
			v := core.NewRecord(col)
			v.Set("runtime", runtime.Id)
			v.Set("pool", pool)
			v.Set("version", latest+1)
			v.Set("definition_hash", hash)
			v.Set("rpc", runtime.GetString("rpc"))
			v.Set("runtime_version", runtime.GetString("version"))
			v.Set("status", "queued")
			v.Set("snapshot", fmt.Sprintf("templates/%s/v%d@ready", runtime.Id, latest+1))
			if err := txApp.Save(v); err != nil {
				return err
			}
			queued++
		}
		return nil
	})
	return queued, err
}

// retireUnusedRuntimeVersions marks ready or failed versions retired when no template
// is still needed. Kept: the newest ready version of each runtime on each pool (so the
// next deploy has one), the newest finished one when it failed (so its build log stays
// until a newer build of that runtime finishes), anything a service, cell, checkout or
// build is using, and anything queued or building. The runner destroys a retired
// version's dataset and then the record goes away; see dropOrphanedRuntimeVersions for
// a runner that's gone.
func retireUnusedRuntimeVersions(app core.App) int {
	used, err := runtimeVersionsInUse(app)
	if err != nil {
		app.Logger().Error("retiring runtime versions", "error", err)
		return 0
	}
	runtimes, err := app.FindAllRecords("runtimes")
	if err != nil {
		app.Logger().Error("retiring runtime versions", "error", err)
		return 0
	}
	disabledBase := map[string]bool{}
	for _, rt := range runtimes {
		if rt.GetBool("base") && !rt.GetBool("enabled") {
			disabledBase[rt.Id] = true
		}
	}
	versions, err := app.FindAllRecords("runtime_versions")
	if err != nil {
		app.Logger().Error("retiring runtime versions", "error", err)
		return 0
	}
	// runtime + pool → highest ready version, and highest finished (ready or failed) one.
	newest, finished := map[string]*core.Record{}, map[string]*core.Record{}
	higher := func(m map[string]*core.Record, k string, v *core.Record) {
		if cur := m[k]; cur == nil || v.GetInt("version") > cur.GetInt("version") {
			m[k] = v
		}
	}
	for _, v := range versions {
		k := v.GetString("runtime") + "/" + v.GetString("pool")
		switch v.GetString("status") {
		case "ready":
			higher(newest, k, v)
			higher(finished, k, v)
		case "failed":
			higher(finished, k, v)
		}
	}
	retired := 0
	for _, v := range versions {
		switch v.GetString("status") {
		case "queued", "building", "retired":
			continue
		}
		if used[v.Id] {
			continue
		}
		k := v.GetString("runtime") + "/" + v.GetString("pool")
		// A disabled base does not keep its newest ready version. Once nothing
		// clones it, disabling the base lets the datasets retire.
		if disabledBase[v.GetString("runtime")] {
			if finished[k] != nil && finished[k].Id == v.Id && v.GetString("status") == "failed" {
				continue
			}
		} else if newest[k] != nil && newest[k].Id == v.Id || finished[k] != nil && finished[k].Id == v.Id {
			continue
		}
		v.Set("status", "retired")
		if err := app.Save(v); err != nil {
			app.Logger().Error("retiring runtime version", "id", v.Id, "error", err)
			continue
		}
		retired++
	}
	dropOrphanedRuntimeVersions(app)
	return retired
}

// dropOrphanedRuntimeVersions removes retired versions no runner will ever report
// destroyed: the runner that built it was deleted (which clears built_by) or is dead.
// Its datasets went with that machine.
func dropOrphanedRuntimeVersions(app core.App) {
	retired, err := app.FindAllRecords("runtime_versions", dbx.HashExp{"status": "retired"})
	if err != nil {
		app.Logger().Error("dropping orphaned runtime versions", "error", err)
		return
	}
	for _, v := range retired {
		if id := v.GetString("built_by"); id != "" {
			if r, err := app.FindRecordById("runners", id); err == nil && r.GetString("status") != "dead" {
				continue
			}
		}
		if err := app.Delete(v); err != nil {
			app.Logger().Error("dropping orphaned runtime version", "id", v.Id, "error", err)
		}
	}
}

// runtimeVersionsInUse is every runtime version whose template a service, a cell,
// or a checkout/build still needs.
func runtimeVersionsInUse(app core.App) (map[string]bool, error) {
	var rows []struct {
		ID string `db:"runtime_version"`
	}
	err := app.DB().NewQuery(`
		SELECT DISTINCT runtime_version AS runtime_version FROM releases
		WHERE runtime_version != ''
		AND (
			id IN (SELECT release FROM services WHERE release != '')
			OR id IN (SELECT release FROM cells WHERE release != '')
			OR status IN ('queued', 'checking_out', 'building')
		)
		UNION
		SELECT parent_version AS runtime_version FROM runtime_versions
		WHERE parent_version != '' AND status != 'retired'`).All(&rows)
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, r := range rows {
		used[r.ID] = true
	}
	return used, nil
}

// clientIPHeaderRe is an HTTP header field name (an RFC 9110 token).
var clientIPHeaderRe = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]{1,64}$")

// clientIPHeaderReserved are headers kproxy or HTTP itself sets or depends on, which a runtime's
// client_ip_header must not replace.
var clientIPHeaderReserved = []string{"host", "content-length", "transfer-encoding", "connection", "upgrade", "cookie", "forwarded", "te", "trailer", "keep-alive", "proxy-connection"}

func clientIPHeaderValid(name string) bool {
	lower := strings.ToLower(name)
	return clientIPHeaderRe.MatchString(name) && !slices.Contains(clientIPHeaderReserved, lower) && !strings.HasPrefix(lower, "x-angel-")
}
