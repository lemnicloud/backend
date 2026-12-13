package platform

import (
	"slices"
	"sort"
	"strings"

	"angelcloud/backend/internal/skills"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Model is a tier group as users see it: a name, a description, its tiers, and the runtimes
// built for the runner pool it's on. Pool internals (architecture, overcommit) stay with
// operators; the pool's id is there because a volume can only attach to a service whose
// tier runs on the volume's pool.
type Model struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Pool        string `json:"pool"`
	// Region is where the group's tiers run.
	Region   ModelRegion    `json:"region"`
	Tiers    []ModelTier    `json:"tiers"`
	Runtimes []ModelRuntime `json:"runtimes"`
}

// ModelRegion is the region a tier group runs in.
type ModelRegion struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	DisplayName    string `json:"display_name"`
	Country        string `json:"country"`
	ServicesDomain string `json:"services_domain"`
}

type ModelTier struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	CPU      float64 `json:"cpu"`
	MemoryMB int     `json:"memory_mb"`
	// Scratch per cell, in MB. A quarter of memory, capped at 256, unless the tier sets tmpfs_mb.
	TmpfsMB int `json:"tmpfs_mb"`
	// Disk I/O limits per cell; zero (left out) means no limit.
	DiskReadMBps  int `json:"disk_read_mbps,omitempty"`
	DiskWriteMBps int `json:"disk_write_mbps,omitempty"`
	// Network caps per cell, in Mbit/s, for the internet and the load balancer.
	// Private networks aren't capped. Zero (left out) means no limit.
	NetUpMbps   int `json:"net_up_mbps,omitempty"`
	NetDownMbps int `json:"net_down_mbps,omitempty"`
	// Price of one cell for an hour, in billionths of a dollar. Zero is free.
	CreditsPerHour float64 `json:"credits_per_hour"`
}

type ModelRuntime struct {
	RPC         bool   `json:"rpc,omitempty"`
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	Description string `json:"description"`
	// The newest ready build for the model's pool, such as Bun's 1.4.5. Empty when the
	// runtime has no ready build there yet.
	Version string `json:"version,omitempty"`
	Icon    string `json:"icon"` // URL path of the uploaded icon, or "" for the console's default
	// A typical entrypoint on this runtime, for the Entrypoint input's placeholder.
	ExampleEntrypoint string `json:"example_entrypoint"`
	// Initial contents for a service created with the single-file editor.
	ExampleSourceFilename     string `json:"example_source_filename,omitempty"`
	ExampleSourceCode         string `json:"example_source_code,omitempty"`
	ExampleBuildScript        string `json:"example_build_script,omitempty"`
	ExampleBuildScriptPrefill bool   `json:"example_build_script_prefill,omitempty"`
	ExampleEntrypointEditor   string `json:"example_entrypoint_editor,omitempty"`
	// CompiledDefault checks Compiled on the new-service form. The two examples are the
	// repository placeholder and the path copied in when Code editor is selected.
	CompiledDefault           bool   `json:"compiled_default,omitempty"`
	TargetBinaryExample       string `json:"target_binary_example,omitempty"`
	TargetBinaryExampleEditor string `json:"target_binary_example_editor,omitempty"`
	// An application: its own command (shown, never editable), its default port,
	// and whether that port is private to the service's network. A runtime can
	// declare a default port too; it is the port a new service starts on.
	Application bool   `json:"application"`
	Entrypoint  string `json:"entrypoint,omitempty"`
	DefaultPort int    `json:"default_port,omitempty"`
	// Additional listeners and path routes a new service starts with. A
	// listener's position in the array is its slot, starting at 1.
	DefaultAdditionalPorts []RuntimeAdditionalPort `json:"default_additional_ports,omitempty"`
	OnDemand               bool                    `json:"ondemand"`
	Private                bool                    `json:"private"`
	// Variables a service on this runtime must set. A secret one can't be stored in the clear.
	// Default is the starting value shown when a service is created.
	RequiredEnvs map[string]RequiredEnv `json:"required_envs,omitempty"`
	// Smallest tier a service on this runtime may use. Zero means no minimum.
	MinCPU      float64 `json:"min_cpu,omitempty"`
	MinMemoryMB int     `json:"min_memory_mb,omitempty"`
	// Whether the runtime offers a console shell.
	Shell bool `json:"shell,omitempty"`
	// Where an application keeps its data, relative to /srv. Empty means the user chooses.
	RequiredMountPath string `json:"required_mount_path,omitempty"`
	// A link to the runtime's own documentation of its environment variables.
	EnvReference string `json:"env_reference,omitempty"`
	// Advisory needs for the new-service form. Creation still succeeds without them.
	Requirements *RuntimeRequirements `json:"requirements,omitempty"`
	// Hosted MCP skill name (use-runtime-<slug>) when this runtime has one.
	Skill string `json:"skill,omitempty"`
}

// RuntimeAdditionalPort is an extra listener a new service on this runtime starts
// with. Its position in the array is its slot, starting at 1. Routes on the same
// entry point at that slot on the new service.
type RuntimeAdditionalPort struct {
	Port   int            `json:"port"`
	Label  string         `json:"label,omitempty"`
	Routes []RuntimeRoute `json:"routes,omitempty"`
}

// RuntimeRoute is a path a new service starts with, routed to the listener that
// declares it. Paths use the same rules as service routes.
type RuntimeRoute struct {
	Path      string `json:"path"`
	Exact     bool   `json:"exact,omitempty"`
	StripPath bool   `json:"strip_path,omitempty"`
}

// modelRuntime is a runtime as users see it: its display name (or name), description and icon.
func modelRuntime(r *core.Record) ModelRuntime {
	mr := ModelRuntime{
		ID: r.Id, Slug: r.GetString("name"), Name: r.GetString("display_name"), Description: r.GetString("description"), ExampleEntrypoint: r.GetString("example_entrypoint"),
		ExampleSourceFilename: r.GetString("example_source_filename"), ExampleSourceCode: r.GetString("example_source_code"), ExampleBuildScript: r.GetString("example_build_script"),
		ExampleBuildScriptPrefill: r.GetBool("example_build_script_prefill"),
		ExampleEntrypointEditor:   r.GetString("example_entrypoint_editor"),
		CompiledDefault:           r.GetBool("compiled_default"), TargetBinaryExample: r.GetString("target_binary_example"),
		TargetBinaryExampleEditor: r.GetString("target_binary_example_editor"),
	}
	if mr.Name == "" {
		mr.Name = r.GetString("name")
	}
	mr.DefaultPort = r.GetInt("default_port")
	if ports, err := parseDefaultAdditionalPorts(r.GetString("default_additional_ports"), r.GetInt("default_port")); err == nil {
		mr.DefaultAdditionalPorts = ports
	}
	if r.GetBool("application") {
		mr.Application, mr.Entrypoint, mr.Private = true, r.GetString("entrypoint"), r.GetBool("private")
	}
	if icon := r.GetString("icon"); icon != "" {
		mr.Icon = "/api/files/" + r.BaseFilesPath() + "/" + icon
	}
	if required, err := parseRequiredEnvs(r.GetString("required_envs")); err == nil && len(required) > 0 {
		mr.RequiredEnvs = required
	}
	mr.OnDemand = r.GetBool("ondemand")
	mr.MinCPU = r.GetFloat("min_cpu")
	mr.MinMemoryMB = r.GetInt("min_memory_mb")
	if requirements, err := parseRuntimeRequirements(r.GetString("requirements")); err == nil && requirementActive(requirements) {
		mr.Requirements = requirements
	}
	mr.RPC = r.GetString("rpc") != ""
	mr.Shell = strings.TrimSpace(r.GetString("shell")) != ""
	mr.EnvReference = r.GetString("env_reference")
	mr.RequiredMountPath = strings.TrimSpace(r.GetString("required_mount_path"))
	if strings.TrimSpace(r.GetString("skill")) != "" {
		mr.Skill = skills.RuntimeSkillName(r.GetString("name"))
	}
	return mr
}

// models lists the tier groups a user can deploy to: those with at least one enabled public
// tier and one enabled runtime built for their pool.
func (p *Platform) models(e *core.RequestEvent) error {
	out, err := ListModels(e.App)
	if err != nil {
		return err
	}
	return e.JSON(200, out)
}

// ListModels is the tier groups a user can deploy to. A group is included only when it has
// an enabled public tier and an enabled runtime built for its pool.
func ListModels(app core.App) ([]Model, error) {
	groups, err := app.FindAllRecords("tier_groups")
	if err != nil {
		return nil, err
	}
	tiers, err := app.FindAllRecords("tiers", dbx.HashExp{"enabled": true, "public": true})
	if err != nil {
		return nil, err
	}
	runtimes, err := app.FindAllRecords("runtimes", dbx.HashExp{"enabled": true})
	if err != nil {
		return nil, err
	}
	sort.SliceStable(tiers, func(i, j int) bool {
		a, b := tiers[i], tiers[j]
		if a.GetInt("sort_order") != b.GetInt("sort_order") {
			return a.GetInt("sort_order") < b.GetInt("sort_order")
		}
		return a.GetInt("memory_mb") < b.GetInt("memory_mb")
	})
	sort.SliceStable(groups, func(i, j int) bool {
		a, b := groups[i], groups[j]
		if a.GetInt("sort_order") != b.GetInt("sort_order") {
			return a.GetInt("sort_order") < b.GetInt("sort_order")
		}
		return a.GetString("name") < b.GetString("name")
	})
	sort.SliceStable(runtimes, func(i, j int) bool {
		a, b := runtimes[i], runtimes[j]
		if a.GetInt("sort_order") != b.GetInt("sort_order") {
			return a.GetInt("sort_order") < b.GetInt("sort_order")
		}
		return a.GetString("name") < b.GetString("name")
	})

	// Only groups on a pool in an enabled region are offered, in the regions' order.
	regionRecords, err := app.FindRecordsByFilter("regions", "enabled = true", "sort_order,name", 0, 0)
	if err != nil {
		return nil, err
	}
	regionOrder := map[string]int{}
	regionByID := map[string]ModelRegion{}
	for i, r := range regionRecords {
		regionOrder[r.Id] = i
		regionByID[r.Id] = ModelRegion{ID: r.Id, Name: r.GetString("name"), DisplayName: r.GetString("display_name"), Country: r.GetString("country"), ServicesDomain: r.GetString("services_domain")}
	}
	pools, err := app.FindAllRecords("runner_pools")
	if err != nil {
		return nil, err
	}
	poolRegion := map[string]string{}
	for _, p := range pools {
		poolRegion[p.Id] = p.GetString("region")
	}
	// SQLite takes bare columns from the row supplying the single MAX.
	// (runtime, pool, version) is unique, so the winning row is unambiguous.
	// Keep historical build records out of the request's working set.
	var versions []struct {
		Runtime string
		Pool    string
		Label   string
		Latest  int
	}
	err = app.DB().NewQuery(`SELECT runtime, pool, runtime_version AS label, MAX(version) AS latest
		FROM runtime_versions WHERE status = 'ready' GROUP BY runtime, pool`).All(&versions)
	if err != nil {
		return nil, err
	}
	newest := make(map[string]string, len(versions))
	for _, v := range versions {
		newest[v.Runtime+"/"+v.Pool] = v.Label
	}

	tiersByGroup := make(map[string][]*core.Record)
	for _, t := range tiers {
		group := t.GetString("group")
		tiersByGroup[group] = append(tiersByGroup[group], t)
	}
	runtimesByPool := make(map[string][]*core.Record)
	for _, r := range runtimes {
		if !r.GetBool("base") {
			for _, pool := range r.GetStringSlice("pools") {
				runtimesByPool[pool] = append(runtimesByPool[pool], r)
			}
		}
	}

	out := []Model{}
	for _, g := range groups {
		pool := g.GetString("pool")
		region, ok := regionByID[poolRegion[pool]]
		if !ok {
			continue
		}
		m := Model{ID: g.Id, Name: g.GetString("display_name"), Description: g.GetString("description"), Pool: pool, Region: region, Tiers: []ModelTier{}, Runtimes: []ModelRuntime{}}
		if m.Name == "" {
			m.Name = g.GetString("name")
		}
		for _, t := range tiersByGroup[g.Id] {
			m.Tiers = append(m.Tiers, ModelTier{
				ID: t.Id, Name: t.GetString("name"), CPU: t.GetFloat("cpu"), MemoryMB: t.GetInt("memory_mb"), TmpfsMB: tmpfsMB(t),
				DiskReadMBps: t.GetInt("disk_read_mbps"), DiskWriteMBps: t.GetInt("disk_write_mbps"),
				NetUpMbps: t.GetInt("net_up_mbps"), NetDownMbps: t.GetInt("net_down_mbps"),
				CreditsPerHour: t.GetFloat("credits_per_hour"),
			})
		}
		for _, r := range runtimesByPool[pool] {
			detail := modelRuntime(r)
			detail.Version = newest[r.Id+"/"+pool]
			m.Runtimes = append(m.Runtimes, detail)
		}
		if len(m.Tiers) > 0 && len(m.Runtimes) > 0 {
			out = append(out, m)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return regionOrder[out[i].Region.ID] < regionOrder[out[j].Region.ID] })
	return out, nil
}

// RuntimeSummary is one runtime as the runtimes list shows it: who it is, its minimum size,
// and the smallest tier that meets that minimum in each model it runs on. It leaves out the
// runtime's example code and other detail, which a request for that one runtime returns.
type RuntimeSummary struct {
	ID          string         `json:"id"`
	Slug        string         `json:"slug"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Application bool           `json:"application"`
	MinCPU      float64        `json:"min_cpu,omitempty"`
	MinMemoryMB int            `json:"min_memory_mb,omitempty"`
	Skill       string         `json:"skill,omitempty"`
	Models      []RuntimeModel `json:"models"`
}

// RuntimeModel is a model a runtime runs on. A summary names its smallest eligible tier; a
// runtime's detail lists every eligible tier, smallest first.
type RuntimeModel struct {
	ID           string      `json:"id"`
	Name         string      `json:"name"`
	Region       string      `json:"region"`
	SmallestTier *ModelTier  `json:"smallest_tier,omitempty"`
	Tiers        []ModelTier `json:"tiers,omitempty"`
}

// RuntimeDetail is one runtime with everything the new-service form uses, and the tiers it
// may run on.
type RuntimeDetail struct {
	ModelRuntime
	Models []RuntimeModel `json:"models"`
}

// eligibleTiers are a model's tiers that meet a runtime's minimum, smallest first: least CPU,
// then memory, then price.
func eligibleTiers(tiers []ModelTier, runtime ModelRuntime) []ModelTier {
	var out []ModelTier
	for _, tier := range tiers {
		if tier.CPU >= runtime.MinCPU && tier.MemoryMB >= runtime.MinMemoryMB {
			out = append(out, tier)
		}
	}
	slices.SortStableFunc(out, func(a, b ModelTier) int {
		switch {
		case a.CPU != b.CPU:
			if a.CPU < b.CPU {
				return -1
			}
			return 1
		case a.MemoryMB != b.MemoryMB:
			return a.MemoryMB - b.MemoryMB
		case a.CreditsPerHour < b.CreditsPerHour:
			return -1
		case a.CreditsPerHour > b.CreditsPerHour:
			return 1
		}
		return 0
	})
	return out
}

// runtimes lists each deployable runtime once, compactly, or with ?runtime= one runtime by
// slug or ID in full. Agents use it to choose a runtime and tier without the whole catalog.
func (p *Platform) runtimes(e *core.RequestEvent) error {
	models, err := ListModels(e.App)
	if err != nil {
		return err
	}
	want := strings.TrimSpace(e.Request.URL.Query().Get("runtime"))
	var order []string
	byID := map[string]*RuntimeDetail{}
	for _, model := range models {
		for _, runtime := range model.Runtimes {
			if want != "" && runtime.ID != want && runtime.Slug != want {
				continue
			}
			detail := byID[runtime.ID]
			if detail == nil {
				detail = &RuntimeDetail{ModelRuntime: runtime}
				byID[runtime.ID] = detail
				order = append(order, runtime.ID)
			}
			tiers := eligibleTiers(model.Tiers, runtime)
			if len(tiers) == 0 {
				continue
			}
			detail.Models = append(detail.Models, RuntimeModel{ID: model.ID, Name: model.Name, Region: model.Region.Name, Tiers: tiers})
		}
	}
	if want != "" {
		if len(order) == 0 {
			return e.NotFoundError("Runtime not found. List runtimes to see their slugs.", nil)
		}
		detail := byID[order[0]]
		if detail.Models == nil {
			detail.Models = []RuntimeModel{}
		}
		return e.JSON(200, detail)
	}
	out := make([]RuntimeSummary, 0, len(order))
	for _, id := range order {
		detail := byID[id]
		summary := RuntimeSummary{ID: detail.ID, Slug: detail.Slug, Name: detail.Name, Description: detail.Description,
			Application: detail.Application, MinCPU: detail.MinCPU, MinMemoryMB: detail.MinMemoryMB, Skill: detail.Skill, Models: []RuntimeModel{}}
		for _, model := range detail.Models {
			smallest := model.Tiers[0]
			summary.Models = append(summary.Models, RuntimeModel{ID: model.ID, Name: model.Name, Region: model.Region, SmallestTier: &smallest})
		}
		out = append(out, summary)
	}
	return e.JSON(200, out)
}
