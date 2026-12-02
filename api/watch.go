// Package api holds the types of the backend's internal API, shared with the runner.
package api

import "encoding/json"

// RegisterRequest is sent once by a new runner, with a pool join token.
type RegisterRequest struct {
	Token          string `json:"token"`
	Name           string `json:"name"`
	MachineArch    string `json:"machine_arch"`
	OSVersion      int    `json:"osversion"`
	CPUCount       int    `json:"cpu_count"`
	MemoryBytes    int64  `json:"memory_bytes"`
	PrivateAddress string `json:"private_address"`
}

// RegisterResponse carries the runner's credentials. The secret is shown only once;
// the runner logs in with name and secret through the runners auth collection.
type RegisterResponse struct {
	RunnerID string `json:"runner_id"`
	Name     string `json:"name"`
	Secret   string `json:"secret"`
	PoolID   string `json:"pool_id"`
}

// Heartbeat is sent periodically by every runner.
type Heartbeat struct {
	AppliedRevision int64 `json:"applied_revision"`
	// RepoUsage is repository disk on this runner, keyed by namespace id.
	// Omitted until the runner has measured.
	RepoUsage map[string]RepoDisk `json:"repo_usage,omitempty"`
}

// RepoDisk is one namespace's repository disk on a runner.
// Used is repos/<namespace> plus a checkout still at the old repos/<service> path.
// Services is zfs used of repos/<namespace>/<service>, including its git store and release trees.
type RepoDisk struct {
	Used     int64            `json:"used"`
	Services map[string]int64 `json:"services,omitempty"`
	// Datasets is every service dataset the runner holds in this namespace.
	Datasets []string `json:"datasets,omitempty"`
	// VolumeRoot is set when the runner holds volumes/<namespace>, even with nothing in it.
	VolumeRoot bool `json:"volume_root,omitempty"`
	// Caches is zfs used of each family's cache dataset, keyed by the parent service.
	Caches map[string]int64 `json:"caches,omitempty"`
}

// WatchResponse is the full desired state for one runner at one revision.
// It is always complete, never a delta, so a missed response can't leave anything wrong.
type WatchResponse struct {
	Revision int64                      `json:"revision"`
	Runner   Runner                     `json:"runner"`
	Config   map[string]json.RawMessage `json:"config"`
	Runtimes []RuntimeVersion           `json:"runtimes"`
	Releases []Release                  `json:"releases"`
	Cells    []Cell                     `json:"cells"`
	// Private DNS of every network that has cells on this runner.
	Networks []NetworkDNS `json:"networks"`
	// Volumes that live on this runner, attached or not.
	Volumes []Volume `json:"volumes"`
	// Quotas cap repos/<namespace> on this runner. A missing Bytes is no cap.
	Quotas []NamespaceQuota `json:"quotas,omitempty"`
	// Repos are the services whose checkouts live on this runner.
	Repos []Repo `json:"repos,omitempty"`
	// Drops are release datasets this runner should destroy.
	Drops []RepoDrop `json:"drops,omitempty"`
	// NamespaceKeys unlock the encrypted datasets of namespaces with data on this runner.
	// Never serialized to JSON, so they can't end up in a log or a file by accident.
	NamespaceKeys []NamespaceKey `json:"-"`
	// ServiceDrops are service datasets to destroy, because their services no longer exist.
	ServiceDrops []ServiceDrop `json:"service_drops,omitempty"`
	// NamespaceDrops are namespaces whose empty roots to destroy: they no longer exist, or
	// have nothing left on this runner.
	NamespaceDrops []string `json:"namespace_drops,omitempty"`
}

// ServiceDrop is one service dataset, repos/<namespace>/<service>, to destroy.
type ServiceDrop struct {
	NamespaceID string `json:"namespace_id"`
	ServiceID   string `json:"service_id"`
}

// NamespaceKey is the raw ZFS key of one namespace.
type NamespaceKey struct {
	NamespaceID string
	ZFSKey      []byte
}

// NamespaceQuota is the repository cap and the build limits for one namespace.
// A nil value is no limit. 0 allows nothing.
type NamespaceQuota struct {
	NamespaceID string `json:"namespace_id"`
	// Bytes caps repos/<namespace>.
	Bytes *int64 `json:"bytes,omitempty"`
	// BuildSeconds is the longest one build may run.
	BuildSeconds *int64 `json:"build_seconds,omitempty"`
	// BuildBytes is the quota of a build's writable clone.
	BuildBytes *int64 `json:"build_bytes,omitempty"`
}

// Repo is one service whose checkout lives on this runner.
type Repo struct {
	NamespaceID string `json:"namespace_id"`
	ServiceID   string `json:"service_id"`
	// TreeID is the release whose dataset the service's current cells mount.
	// Empty for an application, which has no checkout.
	TreeID      string `json:"tree_id,omitempty"`
	Application bool   `json:"application,omitempty"`
	// GitStore is the service whose Git store and build cache this service uses.
	// Empty when that's the service itself.
	GitStore string `json:"git_store,omitempty"`
	// GitGeneration is the generation the family's Git store should be at.
	// 0 means it has never been reset.
	GitGeneration int64 `json:"git_generation,omitempty"`
	// RepoURL and the Git secret are set only while this generation still needs a fetch.
	RepoURL     string   `json:"repo_url,omitempty"`
	GitUsername string   `json:"git_username,omitempty"`
	GitPassword string   `json:"git_password,omitempty"`
	GitSSHKey   string   `json:"git_ssh_key,omitempty"`
	FetchRefs   []string `json:"fetch_refs,omitempty"`
	// BuildCacheGeneration is the family parent's cache generation. The runner replaces
	// the cache when its dataset is behind this, without waiting for a build.
	BuildCacheGeneration int64 `json:"build_cache_generation,omitempty"`
}

// GitStoreService is the service whose Git object store this repo uses.
func (r Repo) GitStoreService() string {
	if r.GitStore != "" {
		return r.GitStore
	}
	return r.ServiceID
}

// RepoDrop is a release dataset the runner should destroy, then report gone.
type RepoDrop struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespace_id"`
	ServiceID   string `json:"service_id"`
}

// Volume is a namespace's volume on this runner: a ZFS dataset under volumes/<namespace>/<id>.
type Volume struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespace_id"`
	SizeMB      int    `json:"size_mb"`
	// The service it's attached to, if any.
	ServiceID string `json:"service_id,omitempty"`
	// "present", or "deleted": destroy the dataset, then report it destroyed.
	DesiredState string `json:"desired_state"`
	// Whether it's served over S3, and whether anyone can read it there. Runners only report these.
	S3     bool `json:"s3,omitempty"`
	Public bool `json:"public,omitempty"`
	// CopyFrom is the volume, on the same runner, whose files a new volume starts with. The
	// runner copies them before it first reports the volume ready.
	CopyFrom        string           `json:"copy_from,omitempty"`
	RestoreSnapshot string           `json:"restore_snapshot,omitempty"`
	Snapshots       []VolumeSnapshot `json:"snapshots,omitempty"`
}

// CellVolume is a volume mounted into a cell, read-write at /srv/<Path>.
type CellVolume struct {
	ID          string `json:"id"`
	NamespaceID string `json:"namespace_id"`
	Path        string `json:"path"`
}

// VolumeSnapshot is one desired native snapshot on a volume.
type VolumeSnapshot struct {
	Backup       *VolumeBackup `json:"backup,omitempty"`
	Status       string        `json:"status"`
	ID           string        `json:"id"`
	DesiredState string        `json:"desired_state"`
}

type VolumeSnapshotStatus struct {
	Backup          *VolumeBackupStatus `json:"backup,omitempty"`
	ID              string              `json:"id"`
	Status          string              `json:"status"`
	Error           string              `json:"error,omitempty"`
	ReferencedBytes int64               `json:"referenced_bytes"`
	UniqueBytes     int64               `json:"unique_bytes"`
}

// VolumeStatus is what a runner reports about a volume.
type VolumeStatus struct {
	SnapshotUsedBytes int64 `json:"snapshot_used_bytes"`
	LiveUsedBytes     int64 `json:"live_used_bytes"`
	// LogicalBytes is zfs logicalreferenced: uncompressed live data, without snapshots.
	LogicalBytes int64                  `json:"logical_bytes,omitempty"`
	Snapshots    []VolumeSnapshotStatus `json:"snapshots,omitempty"`

	Status    string `json:"status"` // "ready" or "failed"
	UsedBytes int64  `json:"used_bytes"`
	Error     string `json:"error,omitempty"`
	// The dataset is gone, after the volume was deleted.
	Destroyed bool `json:"destroyed,omitempty"`
}

// NetworkDNS is what <service>.<network>.internal resolves to inside one network.
type NetworkDNS struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	// Service name → addresses of its running, healthy cells in the network.
	Records map[string][]string `json:"records"`
}

// CellNetwork is a cell's place in its service's private network.
type CellNetwork struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	VXLANID int    `json:"vxlan_id"`
	Bits    int    `json:"bits"` // the range's prefix length
	Address string `json:"address"`
}

type Runner struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	PoolID     string `json:"pool_id"`
	JailSubnet string `json:"jail_subnet"`
}

// RuntimeVersion is a runtime version this runner's pool should have.
type RuntimeVersion struct {
	RPC            string          `json:"rpc,omitempty"`
	ID             string          `json:"id"`
	Runtime        string          `json:"runtime"`
	Version        int             `json:"version"`
	Status         string          `json:"status"`
	DefinitionHash string          `json:"definition_hash"`
	Snapshot       string          `json:"snapshot"`
	BasePackages   json.RawMessage `json:"base_packages"`
	Packages       json.RawMessage `json:"packages"`
	Files          json.RawMessage `json:"files"`
	SetupCommands  json.RawMessage `json:"setup_commands"`
	SmokeTests     json.RawMessage `json:"smoke_tests"`
	// The runner that built it. Only that runner reports the dataset destroyed.
	BuiltBy string `json:"built_by,omitempty"`
	// FreeBSDRelease is the base release this version installs, or its parent's.
	// Empty means the building host's own release.
	FreeBSDRelease string `json:"freebsd_release,omitempty"`
	// HasParent is set when this version clones another runtime's template.
	// A base also has a release and no parent snapshot, so this bit tells them apart.
	HasParent bool `json:"has_parent,omitempty"`
	// ParentVersion is the runtime version to clone. Empty when the parent is not ready yet.
	ParentVersion string `json:"parent_version,omitempty"`
	// ParentSnapshot is that version's snapshot, without the runner's ZFS prefix.
	ParentSnapshot string `json:"parent_snapshot,omitempty"`
	// ServiceUser is the login for UID 1000. Empty means svc.
	ServiceUser string `json:"service_user,omitempty"`
}

// Release is a deploy assigned to this runner to check out.
type Release struct {
	ID          string `json:"id"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name,omitempty"`
	NamespaceID string `json:"namespace_id,omitempty"`
	// VictoriaLogs AccountID for this service's namespace. ProjectID is 0.
	// 0 means the namespace has none. Build output uses it. Runtime builds do not.
	LogAccountID int    `json:"log_account_id,omitempty"`
	RepoURL      string `json:"repo_url"`
	Ref          string `json:"ref"`
	// Commit, when set, is the exact commit to check out: Ref is the same SHA. A runner checks
	// out this commit or fails, and never resolves it as a branch or tag.
	Commit string `json:"commit,omitempty"`
	// SourceFilename and SourceCode describe an editor-backed, single-file release. They are
	// empty for Git-backed releases.
	SourceFilename string `json:"source_filename,omitempty"`
	SourceCode     string `json:"source_code,omitempty"`
	Status         string `json:"status"`
	// Volume mount points in the checkout: kept by git clean, and never tracked files.
	KeepPaths []string `json:"keep_paths,omitempty"`
	// Set when the service has a build script: run after the checkout, as svc, in a
	// throwaway jail of this runtime version, in /srv/<RootDir>, with this environment
	// and the service's tier limits.
	BuildScript    string            `json:"build_script,omitempty"`
	RootDir        string            `json:"root_dir,omitempty"`
	RuntimeVersion string            `json:"runtime_version_id,omitempty"`
	BuildEnv       map[string]string `json:"build_env,omitempty"`
	BuildResources json.RawMessage   `json:"build_resources,omitempty"`
	// CloneFrom is the release dataset to clone for this checkout, when one exists.
	CloneFrom string `json:"clone_from,omitempty"`
	// The service's Git secret, for the checkout: a username and password over HTTPS, or a
	// private key over SSH. Never serialized to JSON, so never logged or stored by accident.
	GitUsername string `json:"-"`
	GitPassword string `json:"-"`
	GitSSHKey   string `json:"-"`
	// GitStore is the service whose Git object store this checkout fetches into: a branch's
	// parent, so a family fetches its repository once per runner. Empty is the release's own.
	GitStore string `json:"git_store,omitempty"`
	// WatchRefs are the branches the store's family deploys. After fetching, the runner
	// reports which of them the repository no longer has.
	WatchRefs []string `json:"watch_refs,omitempty"`
	// BuildCacheGeneration is the family parent's generation when this release was created.
	// 0 means the cache has never been cleared.
	BuildCacheGeneration int64 `json:"build_cache_generation,omitempty"`
	// Compiled publishes one file. TargetBinary is that file, relative to RootDir.
	// Both are copied onto the release when the deploy is created.
	Compiled     bool   `json:"compiled,omitempty"`
	TargetBinary string `json:"target_binary,omitempty"`
	// ReuseCommit is the running release's commit when this checkout can keep that tree.
	// ReuseTree is that release's tree. Both empty means the runner builds as usual.
	ReuseCommit string `json:"reuse_commit,omitempty"`
	ReuseTree   string `json:"reuse_tree,omitempty"`
}

// GitStoreService is the service whose Git object store a release's checkout uses.
func (r Release) GitStoreService() string {
	if r.GitStore != "" {
		return r.GitStore
	}
	return r.ServiceID
}

// GitProbe asks a runner whether a repository can be read, and whether Ref is one of its
// branches or tags. An empty Ref, or a full commit SHA, checks the repository only.
type GitProbe struct {
	NamespaceID string
	RepoURL     string
	Ref         string
	GitUsername string `json:"-"`
	GitPassword string `json:"-"`
	GitSSHKey   string `json:"-"`
}

// GitProbeResult is a probe's answer. Message says why not, as a checkout would.
type GitProbeResult struct {
	OK      bool
	Message string
}

// Cell is one cell placed on this runner: the smallest unit of deployment, one jail
// running one release of a service.
type Cell struct {
	ID          string `json:"id"`
	ServiceID   string `json:"service_id"`
	ServiceName string `json:"service_name"`
	NamespaceID string `json:"namespace_id"`
	// VictoriaLogs AccountID for this namespace. ProjectID is 0. 0 means unassigned.
	LogAccountID int    `json:"log_account_id"`
	Slot         int    `json:"slot"`
	DesiredState string `json:"desired_state"`
	ReleaseID    string `json:"release_id"`
	// TreeID is the release dataset mounted at /srv. Empty for an application.
	TreeID          string          `json:"tree_id,omitempty"`
	CommitSHA       string          `json:"commit_sha"`
	RuntimeVersion  string          `json:"runtime_version_id"`
	RootDir         string          `json:"root_dir"`
	Entrypoint      string          `json:"entrypoint"`
	Port            int             `json:"port"`
	AdditionalPorts []int           `json:"additional_ports,omitempty"`
	PlacedResources json.RawMessage `json:"placed_resources"`
	Network         *CellNetwork    `json:"network,omitempty"`
	Volumes         []CellVolume    `json:"volumes,omitempty"`
	// An application's cell: it has no checkout (its /srv holds only its volumes).
	Application bool `json:"application,omitempty"`
	// The process's complete environment: runtime, user and platform variables (PORT, ANGEL_*).
	// It never changes for a cell: new variables mean a new release and new cells.
	Env map[string]string `json:"env"`
}

// CellStatus is what a runner reports about one of its cells.
type CellStatus struct {
	ActualState    string `json:"actual_state"`
	IP             string `json:"ip,omitempty"`
	Ready          bool   `json:"ready"`
	Restarts       int    `json:"restarts"`
	LastExitReason string `json:"last_exit_reason,omitempty"`
}

// ReleaseStatus is what a runner reports about a checkout it was assigned.
type ReleaseStatus struct {
	Status    string `json:"status"` // checking_out, building, ready or failed
	CommitSHA string `json:"commit_sha,omitempty"`
	Error     string `json:"error,omitempty"`
	// DatasetGone means this release's checkout dataset has been destroyed.
	DatasetGone bool `json:"dataset_gone,omitempty"`
	// RefsChecked says the checkout fetched, so MissingRefs lists the release's WatchRefs the
	// repository has as neither a branch nor a tag.
	RefsChecked bool     `json:"refs_checked,omitempty"`
	MissingRefs []string `json:"missing_refs,omitempty"`
}

// GitStatus is a runner reporting that it has replaced a service's Git store,
// or that the fetch failed and the store was left as it was.
type GitStatus struct {
	Generation int64  `json:"generation"`
	Error      string `json:"error,omitempty"`
}
