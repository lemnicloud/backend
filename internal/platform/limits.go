package platform

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"angelcloud/backend/api"
	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Namespace limits cap what a namespace's services and volumes may be allocated:
//
//   - cpu and memory_mb: tier CPU and memory times cells, summed over services that should
//     be running. Stopped services and builds don't count.
//   - storage_mb: the sizes of its volumes (thin, so this is what may be written, not
//     what has been).
//   - networks: how many private networks it has.
//   - pages: how many pages (static sites) it has.
//   - limit_repo_mb: the cap on the namespace's repository datasets. The runner sets it
//     as the ZFS quota of repos/<namespace>. It is not checked when a service is saved.
//   - limit_build_seconds: the longest one build may run. The runner stops a build that
//     takes longer, and refuses to start one when it is 0.
//   - limit_build_mb: the ZFS quota of a build's writable clone, which holds everything
//     a build writes outside /srv and the build cache.
//
// Operators set one default for every namespace in platform_config, a plain number per key
// (namespaces.limit_cpu, namespaces.limit_memory_mb, namespaces.limit_storage_mb,
// namespaces.limit_networks, namespaces.limit_pages, namespaces.limit_repo_mb,
// namespaces.limit_build_seconds, namespaces.limit_build_mb), and override any of them on one
// namespace with its limit_cpu, limit_memory_mb, limit_storage_mb, limit_networks, limit_pages,
// limit_repo_mb, limit_build_seconds and limit_build_mb fields: 0 uses the default, -1 allows none, above 0 is its own limit. A
// limit set in neither place is no limit. System namespaces have none. Only a change that
// adds to a namespace's allocation is checked, so lowering a limit never breaks what's running.

// Limits is a set of namespace limits; nil means no limit.
type Limits struct {
	CPU       *float64 `json:"cpu,omitempty"`
	MemoryMB  *int     `json:"memory_mb,omitempty"`
	StorageMB *int     `json:"storage_mb,omitempty"`
	Networks  *int     `json:"networks,omitempty"`
	Pages     *int     `json:"pages,omitempty"`
	// RepoQuotaMB caps the namespace's repository datasets, in MB.
	RepoQuotaMB *int `json:"limit_repo_mb,omitempty"`
	// BuildSeconds is the longest one build may run, in seconds. 0 allows no builds.
	BuildSeconds *int `json:"limit_build_seconds,omitempty"`
	// BuildMB is the quota of a build's writable clone, in MB. 0 allows no builds.
	BuildMB *int `json:"limit_build_mb,omitempty"`
}

// Usage is what a namespace has allocated against its limits.
type Usage struct {
	CPU       float64 `json:"cpu"`
	MemoryMB  int     `json:"memory_mb"`
	StorageMB int     `json:"storage_mb"`
	// VolumeUsedBytes is the bytes stored in the namespace's volumes.
	VolumeUsedBytes         int64 `json:"volume_used_bytes"`
	VolumeSnapshotUsedBytes int64 `json:"volume_snapshot_used_bytes"`
	Networks                int   `json:"networks"`
	Pages                   int   `json:"pages"`
	// CreditsPerHour is the running cells plus storage, at the sizes now.
	CreditsPerHour float64 `json:"credits_per_hour"`
	// StorageCreditsPerHour is the storage part of CreditsPerHour: repository bytes and volume
	// bytes used, at the disk price or the S3 price, each rounded up to the next MB.
	StorageCreditsPerHour float64 `json:"storage_credits_per_hour"`
	// OndemandEstimatedCreditsPerHour is a planning estimate for running on-demand services, not
	// part of CreditsPerHour: one cell of each, awake a quarter of the time. Billing charges the
	// minutes a cell is actually awake.
	OndemandEstimatedCreditsPerHour float64 `json:"ondemand_estimated_credits_per_hour"`
	// RepoMB is how much repository disk the namespace uses, rounded up to the next MB.
	RepoMB int `json:"repo_mb"`
	// Repos is each service's repository disk, in bytes, without its build cache.
	// A service with none is omitted.
	Repos []ServiceRepo `json:"repos,omitempty"`
	// BuildCaches is each family's build cache, keyed by the parent service, summed across runners.
	BuildCaches []ServiceRepo `json:"build_caches,omitempty"`
}

// ServiceRepo is one service's repository disk, summed across runners.
type ServiceRepo struct {
	ServiceID string `json:"service_id"`
	Bytes     int64  `json:"bytes"`
}

const (
	limitCPUKey       = "namespaces.limit_cpu"
	limitMemoryKey    = "namespaces.limit_memory_mb"
	limitStorageKey   = "namespaces.limit_storage_mb"
	limitNetworksKey  = "namespaces.limit_networks"
	limitPagesKey     = "namespaces.limit_pages"
	limitRepoKey      = "namespaces.limit_repo_mb"
	limitBuildSecKey  = "namespaces.limit_build_seconds"
	limitBuildMBKey   = "namespaces.limit_build_mb"
	userNamespacesKey = "namespaces.user_creation"
	cpuEpsilon        = 1e-9
)

// validateLimitConfig checks a default limit's value: a number, 0 or more, and a whole
// number of MB for memory and storage.
func validateLimitConfig(key, raw string) error {
	var v float64
	if err := json.Unmarshal([]byte(raw), &v); err != nil || v < 0 || key != limitCPUKey && v != math.Trunc(v) {
		msg := "Must be a whole number of MB, 0 or more."
		switch key {
		case limitCPUKey:
			msg = "Must be a number of vCPU, 0 or more."
		case limitNetworksKey, limitPagesKey:
			msg = "Must be a whole number, 0 or more."
		case limitRepoKey, limitBuildMBKey:
			msg = "Must be a whole number of MB, 0 or more."
		case limitBuildSecKey:
			msg = "Must be a whole number of seconds, 0 or more."
		}
		return validation.Errors{"value": validation.NewError("validation_limit", msg)}
	}
	return nil
}

// configRaw reads a global platform_config value as raw JSON, or "" when it isn't set.
func configRaw(app core.App, key string) string {
	rec, err := app.FindFirstRecordByFilter("platform_config", "key = {:k} && scope = 'global'", dbx.Params{"k": key})
	if err != nil {
		return ""
	}
	return rec.GetString("value")
}

// configNumber reads a global platform_config value that is a number; ok is false when
// it isn't set.
func configNumber(app core.App, key string) (v float64, ok bool) {
	return v, json.Unmarshal([]byte(configRaw(app, key)), &v) == nil
}

// userNamespacesAllowed reports whether every user may create shared namespaces. Unset means yes.
func userNamespacesAllowed(app core.App) bool {
	var allowed bool
	if err := json.Unmarshal([]byte(configRaw(app, userNamespacesKey)), &allowed); err != nil {
		return true
	}
	return allowed
}

// userMayCreateNamespaces reports whether this user may create a shared namespace.
// The platform switch allows every user when it is unset or true. When it is false,
// only a namespace creator or superadmin may create one.
func userMayCreateNamespaces(app core.App, user *core.Record) bool {
	if userNamespacesAllowed(app) {
		return true
	}
	return user != nil && (user.GetBool("namespace_creator") || isNamespaceSuperadmin(user))
}

// namespaceLimitFields are a namespace's own limits: 0 uses the default, -1 allows none.
// credits is not one of them. 0 is an empty balance and a negative number is debt.
var namespaceLimitFields = []string{"limit_cpu", "limit_memory_mb", "limit_storage_mb", "limit_networks", "limit_pages", "limit_repo_mb", "limit_build_seconds", "limit_build_mb"}

// namespaceLimits is a namespace's effective limits: the platform default, with the
// namespace's own limit fields taking precedence one by one.
func namespaceLimits(app core.App, ns *core.Record) Limits {
	if ns.GetString("kind") == "system" {
		return Limits{}
	}
	var l Limits
	if v, ok := configNumber(app, limitCPUKey); ok {
		l.CPU = &v
	}
	if v, ok := configNumber(app, limitMemoryKey); ok {
		mem := int(v)
		l.MemoryMB = &mem
	}
	if v, ok := configNumber(app, limitStorageKey); ok {
		storage := int(v)
		l.StorageMB = &storage
	}
	if v, ok := configNumber(app, limitNetworksKey); ok {
		networks := int(v)
		l.Networks = &networks
	}
	if v, ok := configNumber(app, limitPagesKey); ok {
		pages := int(v)
		l.Pages = &pages
	}
	if v := ns.GetFloat("limit_cpu"); v != 0 {
		cpu := max(v, 0)
		l.CPU = &cpu
	}
	if v := ns.GetInt("limit_memory_mb"); v != 0 {
		mem := max(v, 0)
		l.MemoryMB = &mem
	}
	if v := ns.GetInt("limit_storage_mb"); v != 0 {
		storage := max(v, 0)
		l.StorageMB = &storage
	}
	if v := ns.GetInt("limit_networks"); v != 0 {
		networks := max(v, 0)
		l.Networks = &networks
	}
	if v := ns.GetInt("limit_pages"); v != 0 {
		pages := max(v, 0)
		l.Pages = &pages
	}
	if v, ok := configNumber(app, limitRepoKey); ok {
		repo := int(v)
		l.RepoQuotaMB = &repo
	}
	if v := ns.GetInt("limit_repo_mb"); v != 0 {
		repo := max(v, 0)
		l.RepoQuotaMB = &repo
	}
	if v, ok := configNumber(app, limitBuildSecKey); ok {
		secs := int(v)
		l.BuildSeconds = &secs
	}
	if v, ok := configNumber(app, limitBuildMBKey); ok {
		mb := int(v)
		l.BuildMB = &mb
	}
	if v := ns.GetInt("limit_build_seconds"); v != 0 {
		secs := max(v, 0)
		l.BuildSeconds = &secs
	}
	if v := ns.GetInt("limit_build_mb"); v != 0 {
		mb := max(v, 0)
		l.BuildMB = &mb
	}
	return l
}

// repoQuotaBytes is the resolved repository cap in bytes. Nil means no cap.
func repoQuotaBytes(mb *int) *int64 {
	if mb == nil {
		return nil
	}
	b := int64(*mb) << 20
	return &b
}

// wholeInt64 widens an optional whole-number limit for the runner protocol.
func wholeInt64(n *int) *int64 {
	if n == nil {
		return nil
	}
	v := int64(*n)
	return &v
}

// validateNamespaceLimits refuses a limit field below 0 other than -1, such as -0.5.
func validateNamespaceLimits(ns *core.Record) error {
	for _, f := range namespaceLimitFields {
		if v := ns.GetFloat(f); v < 0 && v != -1 {
			return validation.Errors{f: validation.NewError("validation_limit", "Use 0 for the platform default, -1 for none, or a positive limit.")}
		}
	}
	return nil
}

// ondemandAwakeShare is how much of the time an on-demand cell is assumed to be awake when
// estimating its cost. The new-service review uses the same share.
const ondemandAwakeShare = 0.25

// namespaceUsage is what a namespace has allocated, leaving out one service and one volume
// (the ones being changed, counted separately by the caller).
func namespaceUsage(app core.App, namespaceID, exceptService, exceptVolume string) (Usage, error) {
	var u Usage
	var compute struct {
		CPU      float64 `db:"cpu"`
		Memory   int     `db:"memory"`
		Credits  float64 `db:"credits"`
		Ondemand float64 `db:"ondemand"`
	}
	err := app.DB().NewQuery(`
		SELECT COALESCE(SUM(t.cpu * s.cell_count), 0) AS cpu, COALESCE(SUM(t.memory_mb * s.cell_count), 0) AS memory,
			COALESCE(SUM(CASE WHEN s.ondemand THEN 0 ELSE t.credits_per_hour * s.cell_count END), 0) AS credits,
			COALESCE(SUM(CASE WHEN s.ondemand THEN t.credits_per_hour ELSE 0 END), 0) AS ondemand
		FROM services s JOIN tiers t ON t.id = s.tier
		WHERE s.namespace = {:ns} AND s.desired_state = 'running' AND s.id != {:svc}`).
		Bind(dbx.Params{"ns": namespaceID, "svc": exceptService}).One(&compute)
	if err != nil {
		return u, err
	}
	var storage struct {
		MB int `db:"mb"`
	}
	err = app.DB().NewQuery(`
		SELECT COALESCE(SUM(size_mb), 0) AS mb FROM volumes
		WHERE namespace = {:ns} AND id != {:vol}`).
		Bind(dbx.Params{"ns": namespaceID, "vol": exceptVolume}).One(&storage)
	if err != nil {
		return u, err
	}
	networks, err := app.CountRecords("networks", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return u, err
	}
	pages, err := app.CountRecords("pages", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return u, err
	}
	u.CPU, u.MemoryMB, u.StorageMB, u.VolumeUsedBytes, u.Networks, u.CreditsPerHour = compute.CPU, compute.Memory, storage.MB, 0, int(networks), compute.Credits
	u.Pages = int(pages)
	u.OndemandEstimatedCreditsPerHour = compute.Ondemand * ondemandAwakeShare
	var usedBytes struct {
		Bytes     int64 `db:"bytes"`
		S3        int64 `db:"s3"`
		Snapshots int64 `db:"snapshots"`
	}
	err = app.DB().NewQuery(`
		SELECT COALESCE(SUM(used_bytes), 0) AS bytes, COALESCE(SUM(snapshot_used_bytes),0) AS snapshots, COALESCE(SUM(CASE WHEN s3 THEN used_bytes ELSE 0 END), 0) AS s3 FROM volumes
		WHERE namespace = {:ns}`).
		Bind(dbx.Params{"ns": namespaceID}).One(&usedBytes)
	if err != nil {
		return u, err
	}
	u.VolumeUsedBytes = usedBytes.Bytes
	u.VolumeSnapshotUsedBytes = usedBytes.Snapshots
	var repoBytes int64
	u.RepoMB, repoBytes, u.Repos, u.BuildCaches, err = namespaceRepoUsage(app, namespaceID)
	if err != nil {
		return u, err
	}
	if ns, err := app.FindRecordById("namespaces", namespaceID); err == nil && ns.GetString("kind") != "system" {
		u.StorageCreditsPerHour = storageHourlyCredits(app, float64(usedBytes.Bytes-usedBytes.S3)+float64(repoBytes), float64(usedBytes.S3))
		u.CreditsPerHour += u.StorageCreditsPerHour
	}
	return u, nil
}

// namespaceRepoUsage sums repository bytes runners have reported for one namespace,
// skipping dead runners. The total is rounded up to the next MB. Each service's bytes
// stay exact.
func namespaceRepoUsage(app core.App, namespaceID string) (int, int64, []ServiceRepo, []ServiceRepo, error) {
	runners, err := app.FindAllRecords("runners")
	if err != nil {
		return 0, 0, nil, nil, err
	}
	var bytes int64
	perService := map[string]int64{}
	perCache := map[string]int64{}
	for _, r := range runners {
		if r.GetString("status") == "dead" {
			continue
		}
		disk, ok := decodeRepoUsage(r)[namespaceID]
		if !ok {
			continue
		}
		bytes += disk.Used
		for id, n := range disk.Services {
			perService[id] += n
		}
		for id, n := range disk.Caches {
			perCache[id] += n
		}
	}
	var repos []ServiceRepo
	for id, n := range perService {
		n -= perCache[id]
		if n < 0 {
			n = 0
		}
		if n > 0 {
			repos = append(repos, ServiceRepo{ServiceID: id, Bytes: n})
		}
	}
	slices.SortFunc(repos, func(a, b ServiceRepo) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	var caches []ServiceRepo
	for id, n := range perCache {
		if n > 0 {
			caches = append(caches, ServiceRepo{ServiceID: id, Bytes: n})
		}
	}
	slices.SortFunc(caches, func(a, b ServiceRepo) int { return strings.Compare(a.ServiceID, b.ServiceID) })
	if bytes <= 0 {
		return 0, 0, repos, caches, nil
	}
	return int((bytes + (1 << 20) - 1) >> 20), bytes, repos, caches, nil
}

// decodeRepoUsage reads a runner's repo_usage.
func decodeRepoUsage(r *core.Record) map[string]api.RepoDisk {
	out := map[string]api.RepoDisk{}
	if err := r.UnmarshalJSONField("repo_usage", &out); err != nil {
		return nil
	}
	return out
}

// serviceAllocation is the CPU and memory a service takes from its namespace.
// Scratch (tmpfs_mb) is host memory beside the tier cap and is not included.
func serviceAllocation(app core.App, svc *core.Record) (float64, int) {
	if svc.GetString("desired_state") != "running" {
		return 0, 0
	}
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		return 0, 0
	}
	cells := svc.GetInt("cell_count")
	return tier.GetFloat("cpu") * float64(cells), tier.GetInt("memory_mb") * cells
}

// checkServiceLimits refuses a service change that adds CPU or memory beyond its
// namespace's limits.
func checkServiceLimits(app core.App, svc *core.Record) error {
	cpu, mem := serviceAllocation(app, svc)
	var oldCPU float64
	var oldMem int
	if !svc.IsNew() {
		oldCPU, oldMem = serviceAllocation(app, svc.Original())
	}
	growsCPU, growsMem := cpu > oldCPU+cpuEpsilon, mem > oldMem
	if svc.GetBool("ondemand") && (svc.IsNew() || !svc.Original().GetBool("ondemand")) {
		growsCPU, growsMem = cpu > 0, mem > 0
	}
	if !growsCPU && !growsMem {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil {
		return nil // validated elsewhere
	}
	limits := namespaceLimits(app, ns)
	if limits.CPU == nil && limits.MemoryMB == nil {
		return nil
	}
	used, err := namespaceUsage(app, ns.Id, svc.Id, "")
	if err != nil {
		return err
	}
	field := "tier"
	switch {
	case svc.IsNew():
	case svc.GetInt("cell_count") != svc.Original().GetInt("cell_count"):
		field = "cell_count"
	case svc.GetString("desired_state") != svc.Original().GetString("desired_state"):
		field = "desired_state"
	}
	if growsCPU && limits.CPU != nil && used.CPU+cpu > *limits.CPU+cpuEpsilon {
		return validation.Errors{field: validation.NewError("validation_limit_cpu", fmt.Sprintf(
			"This namespace can run %s vCPU in all, and its other running services use %s vCPU. This needs %s vCPU.",
			formatCPU(*limits.CPU), formatCPU(used.CPU), formatCPU(cpu)))}
	}
	if growsMem && limits.MemoryMB != nil && used.MemoryMB+mem > *limits.MemoryMB {
		return validation.Errors{field: validation.NewError("validation_limit_memory", fmt.Sprintf(
			"This namespace can run %s of memory in all, and its other running services use %s. This needs %s.",
			formatMB(*limits.MemoryMB), formatMB(used.MemoryMB), formatMB(mem)))}
	}
	return nil
}

// checkVolumeLimits refuses a new or grown volume beyond its namespace's storage limit.
func checkVolumeLimits(app core.App, v *core.Record) error {
	size := v.GetInt("size_mb")
	if !v.IsNew() && size <= v.Original().GetInt("size_mb") {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", v.GetString("namespace"))
	if err != nil {
		return nil // validated elsewhere
	}
	limit := namespaceLimits(app, ns).StorageMB
	if limit == nil {
		return nil
	}
	used, err := namespaceUsage(app, ns.Id, "", v.Id)
	if err != nil {
		return err
	}
	if used.StorageMB+size > *limit {
		return validation.Errors{"size_mb": validation.NewError("validation_limit_storage", fmt.Sprintf(
			"This namespace can have %s of volumes in all, and its other volumes take %s.",
			formatMB(*limit), formatMB(used.StorageMB)))}
	}
	return nil
}

// checkNetworkLimits refuses another private network once the namespace is at its limit.
func checkNetworkLimits(app core.App, network *core.Record) error {
	if !network.IsNew() {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", network.GetString("namespace"))
	if err != nil {
		return nil // validated elsewhere
	}
	limit := namespaceLimits(app, ns).Networks
	if limit == nil {
		return nil
	}
	used, err := app.CountRecords("networks", dbx.HashExp{"namespace": ns.Id})
	if err != nil {
		return err
	}
	if used < int64(*limit) {
		return nil
	}
	if *limit == 0 {
		return validation.Errors{"namespace": validation.NewError("validation_limit_networks", "This namespace can't have a network.")}
	}
	return validation.Errors{"namespace": validation.NewError("validation_limit_networks", fmt.Sprintf(
		"This namespace can have %s, and it already has %s.",
		formatCount(*limit, "network"), formatCount(int(used), "network")))}
}

// checkPageLimits refuses another page once the namespace is at its limit.
func checkPageLimits(app core.App, page *core.Record) error {
	if !page.IsNew() {
		return nil
	}
	ns, err := app.FindRecordById("namespaces", page.GetString("namespace"))
	if err != nil {
		return nil // validated elsewhere
	}
	limit := namespaceLimits(app, ns).Pages
	if limit == nil {
		return nil
	}
	used, err := app.CountRecords("pages", dbx.HashExp{"namespace": ns.Id})
	if err != nil {
		return err
	}
	if used < int64(*limit) {
		return nil
	}
	if *limit == 0 {
		return validation.Errors{"namespace": validation.NewError("validation_limit_pages", "This namespace can't have a page.")}
	}
	return validation.Errors{"namespace": validation.NewError("validation_limit_pages", fmt.Sprintf(
		"This namespace can have %s, and it already has %s.",
		formatCount(*limit, "page"), formatCount(int(used), "page")))}
}

func formatCount(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return strconv.Itoa(n) + " " + noun + "s"
}

func formatCPU(cpu float64) string {
	return strconv.FormatFloat(cpu, 'f', -1, 64)
}

// formatMB is "512 MB", or "4 GB" when it's a whole number of gigabytes.
func formatMB(mb int) string {
	if mb >= 1024 && mb%1024 == 0 {
		return strconv.Itoa(mb/1024) + " GB"
	}
	return strconv.Itoa(mb) + " MB"
}

// namespaceUsageHandler shows a namespace's members its limits and what it has allocated.
func (p *Platform) namespaceUsageHandler(e *core.RequestEvent) error {
	ns, err := e.App.FindRecordById("namespaces", e.Request.PathValue("id"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "readers") {
		return e.NotFoundError("Namespace not found.", nil)
	}
	used, err := namespaceUsage(e.App, ns.Id, "", "")
	if err != nil {
		return err
	}
	return e.JSON(200, map[string]any{"limits": namespaceLimits(e.App, ns), "used": used})
}
