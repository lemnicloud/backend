package platform

import (
	"encoding/json"
	"fmt"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

func snapshotProto(s *api.WatchResponse) (*runnerv1.Snapshot, error) {
	if s == nil || s.Revision <= 0 || s.Runner.ID == "" {
		return nil, fmt.Errorf("incomplete snapshot")
	}
	out := &runnerv1.Snapshot{
		Revision: s.Revision,
		Runner: &runnerv1.RunnerIdentity{
			Id:         s.Runner.ID,
			Name:       s.Runner.Name,
			PoolId:     s.Runner.PoolID,
			JailSubnet: s.Runner.JailSubnet,
		},
		Config: map[string][]byte{},
	}
	for k, v := range s.Config {
		out.Config[k] = append([]byte(nil), v...)
	}
	for _, rt := range s.Runtimes {
		row, err := runtimeProto(rt)
		if err != nil {
			return nil, err
		}
		out.Runtimes = append(out.Runtimes, row)
	}
	for _, rel := range s.Releases {
		row, err := releaseProto(rel)
		if err != nil {
			return nil, err
		}
		out.Releases = append(out.Releases, row)
	}
	for _, cell := range s.Cells {
		row, err := cellProto(cell)
		if err != nil {
			return nil, err
		}
		out.Cells = append(out.Cells, row)
	}
	for _, n := range s.Networks {
		row := &runnerv1.NetworkDNS{Id: n.ID, Name: n.Name, Records: map[string]*runnerv1.AddressList{}}
		for name, addrs := range n.Records {
			row.Records[name] = &runnerv1.AddressList{Addresses: append([]string(nil), addrs...)}
		}
		out.Networks = append(out.Networks, row)
	}
	for _, v := range s.Volumes {
		size, ok := asInt32(v.SizeMB)
		if !ok {
			return nil, fmt.Errorf("volume %s size is out of range", v.ID)
		}
		out.Volumes = append(out.Volumes, &runnerv1.Volume{
			Id: v.ID, NamespaceId: v.NamespaceID, SizeMb: size, ServiceId: v.ServiceID, DesiredState: v.DesiredState, S3: v.S3, Public: v.Public,
			CopyFromVolumeId: v.CopyFrom, RestoreSnapshotId: v.RestoreSnapshot, Snapshots: volumeSnapshotsProto(v.Snapshots),
		})
	}
	for _, q := range s.Quotas {
		row := &runnerv1.NamespaceQuota{NamespaceId: q.NamespaceID}
		if q.Bytes != nil {
			b := *q.Bytes
			row.Bytes = &b
		}
		row.BuildSeconds, row.BuildBytes = q.BuildSeconds, q.BuildBytes
		out.Quotas = append(out.Quotas, row)
	}
	for _, r := range s.Repos {
		out.Repos = append(out.Repos, &runnerv1.Repo{
			NamespaceId: r.NamespaceID, ServiceId: r.ServiceID, TreeId: r.TreeID, Application: r.Application,
			GitStoreServiceId: r.GitStore, GitGeneration: r.GitGeneration, RepoUrl: r.RepoURL,
			GitUsername: r.GitUsername, GitPassword: r.GitPassword, GitSshKey: r.GitSSHKey,
			FetchRefs: append([]string(nil), r.FetchRefs...), BuildCacheGeneration: r.BuildCacheGeneration,
		})
	}
	for _, d := range s.Drops {
		out.Drops = append(out.Drops, &runnerv1.RepoDrop{Id: d.ID, NamespaceId: d.NamespaceID, ServiceId: d.ServiceID})
	}
	for _, d := range s.ServiceDrops {
		out.ServiceDrops = append(out.ServiceDrops, &runnerv1.ServiceDrop{NamespaceId: d.NamespaceID, ServiceId: d.ServiceID})
	}
	out.NamespaceDrops = append(out.NamespaceDrops, s.NamespaceDrops...)
	for _, k := range s.NamespaceKeys {
		out.NamespaceKeys = append(out.NamespaceKeys, &runnerv1.NamespaceKey{NamespaceId: k.NamespaceID, ZfsKey: k.ZFSKey})
	}
	return out, nil
}

func runtimeProto(rt api.RuntimeVersion) (*runnerv1.RuntimeVersion, error) {
	status, err := runtimeStateProto(rt.Status)
	if err != nil {
		return nil, fmt.Errorf("runtime %s: %w", rt.ID, err)
	}
	version, ok := asInt32(rt.Version)
	if !ok {
		return nil, fmt.Errorf("runtime %s version is out of range", rt.ID)
	}
	return &runnerv1.RuntimeVersion{
		Rpc: rt.RPC, Id: rt.ID, Runtime: rt.Runtime, Version: version, Status: status,
		DefinitionHash: rt.DefinitionHash, Snapshot: rt.Snapshot, BuiltBy: rt.BuiltBy,
		FreebsdRelease: rt.FreeBSDRelease, HasParent: rt.HasParent, ParentVersion: rt.ParentVersion,
		ParentSnapshot: rt.ParentSnapshot, ServiceUser: rt.ServiceUser,
		BasePackagesJson:  append([]byte(nil), rt.BasePackages...),
		PackagesJson:      append([]byte(nil), rt.Packages...),
		FilesJson:         append([]byte(nil), rt.Files...),
		SetupCommandsJson: append([]byte(nil), rt.SetupCommands...),
		SmokeTestsJson:    append([]byte(nil), rt.SmokeTests...),
	}, nil
}

func releaseProto(rel api.Release) (*runnerv1.Release, error) {
	status, err := releaseStateProto(rel.Status)
	if err != nil {
		return nil, fmt.Errorf("release %s: %w", rel.ID, err)
	}
	account, ok := asInt32(rel.LogAccountID)
	if !ok {
		return nil, fmt.Errorf("release %s log account is out of range", rel.ID)
	}
	return &runnerv1.Release{
		Id: rel.ID, ServiceId: rel.ServiceID, ServiceName: rel.ServiceName, NamespaceId: rel.NamespaceID,
		LogAccountId: account, RepoUrl: rel.RepoURL, Ref: rel.Ref, Commit: rel.Commit,
		SourceFilename: rel.SourceFilename, SourceCode: rel.SourceCode, Status: status,
		KeepPaths: append([]string(nil), rel.KeepPaths...), BuildScript: rel.BuildScript,
		RootDir: rel.RootDir, RuntimeVersionId: rel.RuntimeVersion, BuildEnv: copyMap(rel.BuildEnv),
		BuildResourcesJson: append([]byte(nil), rel.BuildResources...), CloneFrom: rel.CloneFrom,
		GitUsername: rel.GitUsername, GitPassword: rel.GitPassword, GitSshKey: rel.GitSSHKey,
		GitStoreServiceId: rel.GitStore, WatchRefs: append([]string(nil), rel.WatchRefs...),
		BuildCacheGeneration: rel.BuildCacheGeneration,
		Compiled:             rel.Compiled, TargetBinary: rel.TargetBinary,
		ReuseCommit: rel.ReuseCommit, ReuseTree: rel.ReuseTree,
	}, nil
}

func cellProto(cell api.Cell) (*runnerv1.Cell, error) {
	desired, err := cellStateProto(cell.DesiredState)
	if err != nil {
		return nil, fmt.Errorf("cell %s: %w", cell.ID, err)
	}
	account, ok := asInt32(cell.LogAccountID)
	if !ok {
		return nil, fmt.Errorf("cell %s log account is out of range", cell.ID)
	}
	slot, ok := asInt32(cell.Slot)
	if !ok {
		return nil, fmt.Errorf("cell %s slot is out of range", cell.ID)
	}
	port, ok := asInt32(cell.Port)
	if !ok {
		return nil, fmt.Errorf("cell %s port is out of range", cell.ID)
	}
	out := &runnerv1.Cell{
		Id: cell.ID, ServiceId: cell.ServiceID, ServiceName: cell.ServiceName, NamespaceId: cell.NamespaceID,
		LogAccountId: account, Slot: slot, DesiredState: desired, ReleaseId: cell.ReleaseID, TreeId: cell.TreeID,
		CommitSha: cell.CommitSHA, RuntimeVersionId: cell.RuntimeVersion, RootDir: cell.RootDir,
		Entrypoint: cell.Entrypoint, Port: port,
		PlacedResourcesJson: append([]byte(nil), cell.PlacedResources...),
		Application:         cell.Application, Env: copyMap(cell.Env),
	}
	for _, port := range cell.AdditionalPorts {
		if port < 1 || port > 65535 {
			return nil, fmt.Errorf("cell %s additional port out of range", cell.ID)
		}
		out.AdditionalPorts = append(out.AdditionalPorts, int32(port))
	}
	for _, v := range cell.Volumes {
		out.Volumes = append(out.Volumes, &runnerv1.CellVolume{Id: v.ID, NamespaceId: v.NamespaceID, Path: v.Path})
	}
	if cell.Network != nil {
		vxlan, ok := asInt32(cell.Network.VXLANID)
		if !ok {
			return nil, fmt.Errorf("cell %s vxlan is out of range", cell.ID)
		}
		bits, ok := asInt32(cell.Network.Bits)
		if !ok {
			return nil, fmt.Errorf("cell %s prefix is out of range", cell.ID)
		}
		out.Network = &runnerv1.CellNetwork{
			Id: cell.Network.ID, Name: cell.Network.Name, VxlanId: vxlan, Bits: bits, Address: cell.Network.Address,
		}
	}
	return out, nil
}

func heartbeatFromProto(h *runnerv1.Heartbeat) api.Heartbeat {
	out := api.Heartbeat{AppliedRevision: h.GetAppliedRevision()}
	if u := h.GetRepoUsage(); u != nil {
		out.RepoUsage = map[string]api.RepoDisk{}
		for ns, disk := range u.GetByNamespace() {
			if disk == nil {
				continue
			}
			out.RepoUsage[ns] = api.RepoDisk{Used: disk.GetUsed(), Services: disk.GetServices(), Datasets: disk.GetDatasets(), VolumeRoot: disk.GetVolumeRoot(), Caches: disk.GetCaches()}
		}
	}
	return out
}

func cellReportFromProto(r *runnerv1.CellReport) (api.CellStatus, error) {
	state, err := cellStateString(r.GetActualState())
	if err != nil {
		return api.CellStatus{}, err
	}
	return api.CellStatus{
		ActualState: state, IP: r.GetIp(), Ready: r.GetReady(),
		Restarts: int(r.GetRestarts()), LastExitReason: r.GetLastExitReason(),
	}, nil
}

func releaseReportFromProto(r *runnerv1.ReleaseReport) (api.ReleaseStatus, error) {
	out := api.ReleaseStatus{CommitSHA: r.GetCommitSha(), Error: r.GetError(), DatasetGone: r.GetDatasetGone(),
		RefsChecked: r.GetRefsChecked(), MissingRefs: append([]string(nil), r.GetMissingRefs()...)}
	if r.GetStatus() == runnerv1.ReleaseState_RELEASE_STATE_UNSPECIFIED && r.GetDatasetGone() {
		return out, nil
	}
	state, err := releaseStateString(r.GetStatus())
	if err != nil {
		return api.ReleaseStatus{}, err
	}
	out.Status = state
	return out, nil
}

func runtimeReportFromProto(r *runnerv1.RuntimeReport) (RuntimeVersionStatus, error) {
	out := RuntimeVersionStatus{
		FreeBSDVersion: r.GetFreebsdVersion(), OSVersion: int(r.GetOsVersion()),
		Packages: append([]string(nil), r.GetPackages()...), SizeBytes: r.GetSizeBytes(), TotalBytes: r.GetTotalBytes(),
		ParentVersion: r.GetParentVersion(), Destroyed: r.GetDestroyed(),
	}
	if len(r.GetAuditJson()) > 0 {
		var audit map[string]any
		if err := json.Unmarshal(r.GetAuditJson(), &audit); err != nil {
			return RuntimeVersionStatus{}, fmt.Errorf("audit is not a JSON object")
		}
		out.Audit = audit
	}
	if r.GetDestroyed() && r.GetStatus() == runnerv1.RuntimeState_RUNTIME_STATE_UNSPECIFIED {
		return out, nil
	}
	state, err := runtimeStateString(r.GetStatus())
	if err != nil {
		return RuntimeVersionStatus{}, err
	}
	out.Status = state
	return out, nil
}

func volumeReportFromProto(r *runnerv1.VolumeReport) (api.VolumeStatus, error) {
	out := api.VolumeStatus{UsedBytes: r.GetUsedBytes(), Error: r.GetError(), Destroyed: r.GetDestroyed(), SnapshotUsedBytes: r.GetSnapshotUsedBytes(), LiveUsedBytes: r.GetLiveUsedBytes(), LogicalBytes: r.GetLogicalBytes()}
	for _, s := range r.GetSnapshots() {
		out.Snapshots = append(out.Snapshots, api.VolumeSnapshotStatus{ID: s.GetId(), Status: s.GetStatus(), Error: s.GetError(), ReferencedBytes: s.GetReferencedBytes(), UniqueBytes: s.GetUniqueBytes(), Backup: api.VolumeBackupStatusFromProto(s.GetBackup())})
	}
	if r.GetDestroyed() && r.GetStatus() == runnerv1.VolumeState_VOLUME_STATE_UNSPECIFIED {
		return out, nil
	}
	state, err := volumeStateString(r.GetStatus())
	if err != nil {
		return api.VolumeStatus{}, err
	}
	out.Status = state
	return out, nil
}

func cellStateProto(s string) (runnerv1.CellState, error) {
	switch s {
	case "pending":
		return runnerv1.CellState_CELL_STATE_PENDING, nil
	case "starting":
		return runnerv1.CellState_CELL_STATE_STARTING, nil
	case "running":
		return runnerv1.CellState_CELL_STATE_RUNNING, nil
	case "stopping":
		return runnerv1.CellState_CELL_STATE_STOPPING, nil
	case "stopped":
		return runnerv1.CellState_CELL_STATE_STOPPED, nil
	case "failed":
		return runnerv1.CellState_CELL_STATE_FAILED, nil
	default:
		return 0, fmt.Errorf("unknown cell state %q", s)
	}
}

func cellStateString(s runnerv1.CellState) (string, error) {
	switch s {
	case runnerv1.CellState_CELL_STATE_PENDING:
		return "pending", nil
	case runnerv1.CellState_CELL_STATE_STARTING:
		return "starting", nil
	case runnerv1.CellState_CELL_STATE_RUNNING:
		return "running", nil
	case runnerv1.CellState_CELL_STATE_STOPPING:
		return "stopping", nil
	case runnerv1.CellState_CELL_STATE_STOPPED:
		return "stopped", nil
	case runnerv1.CellState_CELL_STATE_FAILED:
		return "failed", nil
	default:
		return "", fmt.Errorf("unknown cell state")
	}
}

func releaseStateProto(s string) (runnerv1.ReleaseState, error) {
	switch s {
	case "queued":
		return runnerv1.ReleaseState_RELEASE_STATE_QUEUED, nil
	case "checking_out":
		return runnerv1.ReleaseState_RELEASE_STATE_CHECKING_OUT, nil
	case "building":
		return runnerv1.ReleaseState_RELEASE_STATE_BUILDING, nil
	case "ready":
		return runnerv1.ReleaseState_RELEASE_STATE_READY, nil
	case "failed":
		return runnerv1.ReleaseState_RELEASE_STATE_FAILED, nil
	default:
		return 0, fmt.Errorf("unknown release state %q", s)
	}
}

func releaseStateString(s runnerv1.ReleaseState) (string, error) {
	switch s {
	case runnerv1.ReleaseState_RELEASE_STATE_QUEUED:
		return "queued", nil
	case runnerv1.ReleaseState_RELEASE_STATE_CHECKING_OUT:
		return "checking_out", nil
	case runnerv1.ReleaseState_RELEASE_STATE_BUILDING:
		return "building", nil
	case runnerv1.ReleaseState_RELEASE_STATE_READY:
		return "ready", nil
	case runnerv1.ReleaseState_RELEASE_STATE_FAILED:
		return "failed", nil
	default:
		return "", fmt.Errorf("unknown release state")
	}
}

func runtimeStateProto(s string) (runnerv1.RuntimeState, error) {
	switch s {
	case "queued":
		return runnerv1.RuntimeState_RUNTIME_STATE_QUEUED, nil
	case "building":
		return runnerv1.RuntimeState_RUNTIME_STATE_BUILDING, nil
	case "ready":
		return runnerv1.RuntimeState_RUNTIME_STATE_READY, nil
	case "failed":
		return runnerv1.RuntimeState_RUNTIME_STATE_FAILED, nil
	case "retired":
		return runnerv1.RuntimeState_RUNTIME_STATE_RETIRED, nil
	default:
		return 0, fmt.Errorf("unknown runtime state %q", s)
	}
}

func runtimeStateString(s runnerv1.RuntimeState) (string, error) {
	switch s {
	case runnerv1.RuntimeState_RUNTIME_STATE_QUEUED:
		return "queued", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_BUILDING:
		return "building", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_READY:
		return "ready", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_FAILED:
		return "failed", nil
	case runnerv1.RuntimeState_RUNTIME_STATE_RETIRED:
		return "retired", nil
	default:
		return "", fmt.Errorf("unknown runtime state")
	}
}

func volumeStateString(s runnerv1.VolumeState) (string, error) {
	switch s {
	case runnerv1.VolumeState_VOLUME_STATE_READY:
		return "ready", nil
	case runnerv1.VolumeState_VOLUME_STATE_FAILED:
		return "failed", nil
	default:
		return "", fmt.Errorf("unknown volume state")
	}
}

func copyMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func asInt32(n int) (int32, bool) {
	v := int32(n)
	return v, int(v) == n
}

func volumeSnapshotsProto(snapshots []api.VolumeSnapshot) []*runnerv1.VolumeSnapshot {
	var out []*runnerv1.VolumeSnapshot
	for _, s := range snapshots {
		out = append(out, &runnerv1.VolumeSnapshot{Id: s.ID, DesiredState: s.DesiredState, Status: s.Status, Backup: api.VolumeBackupProto(s.Backup)})
	}
	return out
}
