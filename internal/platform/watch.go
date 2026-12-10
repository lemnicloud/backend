package platform

import (
	"encoding/json"
	"errors"
	"net/netip"
	"slices"
	"strconv"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
)

// runtimeVersionView is one runtime version as the runner builds or keeps it.
// A child whose parent has no ready version on this pool is sent with HasParent
// and an empty parent snapshot, and the runner leaves it queued.
func runtimeVersionView(tx core.App, poolID string, v, rt *core.Record) (api.RuntimeVersion, error) {
	out := api.RuntimeVersion{
		ID:             v.Id,
		RPC:            v.GetString("rpc"),
		Runtime:        rt.GetString("name"),
		Version:        v.GetInt("version"),
		Status:         v.GetString("status"),
		DefinitionHash: v.GetString("definition_hash"),
		Snapshot:       v.GetString("snapshot"),
		BasePackages:   rawJSON(rt, "base_packages"),
		Packages:       rawJSON(rt, "packages"),
		Files:          rawJSON(rt, "files"),
		SetupCommands:  rawJSON(rt, "setup_commands"),
		SmokeTests:     rawJSON(rt, "smoke_tests"),
		BuiltBy:        v.GetString("built_by"),
		FreeBSDRelease: rt.GetString("freebsd_release"),
		ServiceUser:    rt.GetString("service_user"),
	}
	parentID := rt.GetString("parent")
	if parentID == "" {
		return out, nil
	}
	out.HasParent = true
	parent, err := tx.FindRecordById("runtimes", parentID)
	if err != nil {
		return api.RuntimeVersion{}, err
	}
	out.FreeBSDRelease = parent.GetString("freebsd_release")
	if id := v.GetString("parent_version"); id != "" {
		pv, err := tx.FindRecordById("runtime_versions", id)
		if err != nil {
			return api.RuntimeVersion{}, err
		}
		out.ParentVersion = pv.Id
		out.ParentSnapshot = pv.GetString("snapshot")
		return out, nil
	}
	status := v.GetString("status")
	if status != "queued" && status != "building" {
		return out, nil
	}
	ready, err := tx.FindAllRecords("runtime_versions", dbx.HashExp{"runtime": parent.Id, "pool": poolID, "status": "ready"})
	if err != nil {
		return api.RuntimeVersion{}, err
	}
	var newest *core.Record
	for _, candidate := range ready {
		if newest == nil || candidate.GetInt("version") > newest.GetInt("version") {
			newest = candidate
		}
	}
	if newest != nil {
		out.ParentVersion = newest.Id
		out.ParentSnapshot = newest.GetString("snapshot")
	}
	return out, nil
}

// snapshot reads through the concurrent pool. Desired-state mutations advance
// the revision; retry a mixed read rather than monopolizing the write connection.
func snapshot(app core.App, runnerID string) (*api.WatchResponse, error) {
	for attempt := 0; attempt < 3; attempt++ {
		before, err := CurrentRevision(app)
		if err != nil {
			return nil, err
		}
		out, readErr := snapshotRecords(app, runnerID)
		after, err := CurrentRevision(app)
		if err != nil {
			return nil, err
		}
		if before == after {
			return out, readErr
		}
	}
	return nil, errors.New("runner configuration changed while building snapshot")
}

func snapshotRecords(tx core.App, runnerID string) (*api.WatchResponse, error) {
	rev, err := CurrentRevision(tx)
	if err != nil {
		return nil, err
	}
	runner, err := tx.FindRecordById("runners", runnerID)
	if err != nil {
		return nil, err
	}
	pool, err := tx.FindRecordById("runner_pools", runner.GetString("pool"))
	if err != nil {
		return nil, err
	}
	s := &api.WatchResponse{
		Revision: rev,
		Runner: api.Runner{
			ID:         runner.Id,
			Name:       runner.GetString("name"),
			PoolID:     pool.Id,
			JailSubnet: runner.GetString("jail_subnet"),
		},
		Config:   map[string]json.RawMessage{},
		Runtimes: []api.RuntimeVersion{},
		Releases: []api.Release{},
		Cells:    []api.Cell{},
		Networks: []api.NetworkDNS{},
		Volumes:  []api.Volume{},
	}

	// Config: global values, overridden by this runner's scope.
	for _, scope := range []string{"global", "runner:" + runner.Id} {
		recs, err := tx.FindAllRecords("platform_config", dbx.HashExp{"scope": scope})
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			if !runnerConfigKey(r.GetString("key")) {
				continue
			}
			s.Config[r.GetString("key")] = rawJSON(r, "value")
		}
	}

	// Runtime versions this pool should build or have.
	versions, err := tx.FindAllRecords("runtime_versions",
		dbx.HashExp{"pool": pool.Id, "status": []any{"queued", "building", "ready", "retired"}})
	if err != nil {
		return nil, err
	}
	for _, v := range versions {
		rt, err := tx.FindRecordById("runtimes", v.GetString("runtime"))
		if err != nil {
			return nil, err
		}
		view, err := runtimeVersionView(tx, pool.Id, v, rt)
		if err != nil {
			return nil, err
		}
		s.Runtimes = append(s.Runtimes, view)
	}

	// Checkouts assigned to this runner.
	releases, err := tx.FindAllRecords("releases",
		dbx.HashExp{"runner": runner.Id, "status": []any{"queued", "checking_out", "building"}})
	if err != nil {
		return nil, err
	}
	for _, r := range releases {
		svc, err := tx.FindRecordById("services", r.GetString("service"))
		if err != nil {
			return nil, err
		}
		mounts, err := serviceMounts(tx, svc.Id)
		if err != nil {
			return nil, err
		}
		var keep []string
		for _, m := range mounts {
			keep = append(keep, m.Path)
		}
		account := 0
		if ns, err := tx.FindRecordById("namespaces", svc.GetString("namespace")); err == nil {
			account = ns.GetInt("logs_account_id")
		}
		repoURL, err := sealedValue(tx, svc, "repo_url")
		if err != nil {
			return nil, err
		}
		source, err := sealedValue(tx, r, "source_code")
		if err != nil {
			return nil, err
		}
		release := api.Release{
			ID:             r.Id,
			ServiceID:      svc.Id,
			ServiceName:    svc.GetString("name"),
			NamespaceID:    svc.GetString("namespace"),
			LogAccountID:   account,
			RepoURL:        repoURL,
			Ref:            r.GetString("ref"),
			Commit:         pinnedCommit(r),
			SourceFilename: r.GetString("source_filename"),
			SourceCode:     source,
			Status:         r.GetString("status"),
			KeepPaths:      keep,
			RootDir:        releaseRootDir(svc, r),
			Compiled:       r.GetBool("compiled"),
			TargetBinary:   r.GetString("target_binary"),
		}
		if repoURL != "" {
			if err := gitCredentials(tx, svc, &release); err != nil {
				return nil, err
			}
			// A family fetches into its parent's store, and hears which of its branches
			// the repository still has.
			root := familyRoot(tx, svc)
			if root.Id != svc.Id {
				release.GitStore = root.Id
			}
			family, err := familyMembers(tx, root.Id)
			if err != nil {
				return nil, err
			}
			release.WatchRefs = watchRefs(family)
		}
		if script := r.GetString("build_script"); script != "" {
			if err := withBuild(tx, &release, svc, r, script); err != nil {
				return nil, err
			}
		}
		if curID := svc.GetString("release"); curID != "" && curID != r.Id {
			if cur, err := tx.FindRecordById("releases", curID); err == nil {
				if tree := releaseTree(cur); tree != "" && tree != r.Id {
					release.CloneFrom = tree
					// The runner still fetches. It drops the new checkout when this
					// commit and these build inputs match, and that tree is still held.
					commit := cur.GetString("commit_sha")
					fileChanged := r.GetString("source_filename") != "" && editorCommit(r.GetString("source_filename"), source) != commit
					if commit != "" && !fileChanged && sameBuild(cur, r) && treeKept(tx, cur) {
						release.ReuseCommit = commit
						release.ReuseTree = tree
					}
				}
			}
		}
		s.Releases = append(s.Releases, release)
	}

	// Cells placed on this runner, with everything needed to run them.
	cells, err := tx.FindAllRecords("cells", dbx.HashExp{"runner": runner.Id})
	if err != nil {
		return nil, err
	}
	for _, cell := range cells {
		svc, err := tx.FindRecordById("services", cell.GetString("service"))
		if err != nil {
			continue
		}
		rel, err := tx.FindRecordById("releases", cell.GetString("release"))
		if err != nil {
			continue
		}
		account := 0
		if ns, err := tx.FindRecordById("namespaces", cell.GetString("namespace")); err == nil {
			account = ns.GetInt("logs_account_id")
		}
		c := api.Cell{
			ID:              cell.Id,
			ServiceID:       svc.Id,
			ServiceName:     svc.GetString("name"),
			NamespaceID:     cell.GetString("namespace"),
			LogAccountID:    account,
			Slot:            cell.GetInt("slot"),
			DesiredState:    cell.GetString("desired_state"),
			ReleaseID:       rel.Id,
			CommitSHA:       rel.GetString("commit_sha"),
			RuntimeVersion:  rel.GetString("runtime_version"),
			RootDir:         svc.GetString("root_dir"),
			Entrypoint:      rel.GetString("entrypoint"),
			Port:            rel.GetInt("port"),
			AdditionalPorts: additionalPortNumbers(rel),
			PlacedResources: rawJSON(cell, "placed_resources"),
		}
		runtimeEnvs := map[string]string{}
		runtimeName := ""
		if v, err := tx.FindRecordById("runtime_versions", c.RuntimeVersion); err == nil {
			if rt, err := tx.FindRecordById("runtimes", v.GetString("runtime")); err == nil {
				_ = decodeField(rt, "envs", &runtimeEnvs)
				runtimeName = rt.GetString("name")
				c.Application = rt.GetBool("application")
			}
		}
		tierEnvs := map[string]string{}
		tierName := ""
		if tier, err := tx.FindRecordById("tiers", cell.GetString("tier")); err == nil {
			tierEnvs = tierRuntimeEnvs(tier, "envs", runtimeName)
			tierName = tier.GetString("name")
		}
		if !c.Application {
			c.TreeID = releaseTree(rel)
		}
		if c.Env, err = serviceEnv(tx, svc, rel, runtimeEnvs, tierEnvs, false); err != nil {
			return nil, err
		}
		c.Env["ANGEL_CELL_ID"] = cell.Id
		c.Env["ANGEL_CELL_SLOT"] = strconv.Itoa(cell.GetInt("slot"))
		if tierName != "" {
			c.Env["ANGEL_TIER"] = tierName
		}
		// The cell's frozen resource reservation, for runtimes that size their
		// own pools. CPU is fractional; memory is in MiB.
		var placed struct {
			CPU      float64 `json:"cpu"`
			MemoryMB int     `json:"memory_mb"`
		}
		if json.Unmarshal(c.PlacedResources, &placed) == nil {
			if placed.CPU > 0 {
				c.Env["ANGEL_CPU"] = strconv.FormatFloat(placed.CPU, 'f', -1, 64)
			}
			if placed.MemoryMB > 0 {
				c.Env["ANGEL_MEMORY"] = strconv.Itoa(placed.MemoryMB)
			}
		}
		for _, m := range cellMounts(cell) {
			c.Volumes = append(c.Volumes, api.CellVolume{ID: m.Volume, NamespaceID: cell.GetString("namespace"), Path: m.Path})
		}
		if network, prefix, ok := cellNetwork(tx, cell); ok {
			c.Network = &api.CellNetwork{
				ID:      network.Id,
				Name:    network.GetString("name"),
				VXLANID: network.GetInt("vxlan_id"),
				Bits:    prefix.Bits(),
				Address: cell.GetString("network_address"),
			}
			c.Env["ANGEL_NETWORK"] = c.Network.Name
			c.Env["ANGEL_PRIVATE_IP"] = c.Network.Address
			if !slices.ContainsFunc(s.Networks, func(n api.NetworkDNS) bool { return n.ID == network.Id }) {
				dns, err := networkDNS(tx, network)
				if err != nil {
					return nil, err
				}
				s.Networks = append(s.Networks, dns)
			}
		}
		s.Cells = append(s.Cells, c)
	}

	// Volumes that live here, attached or not: the runner keeps their datasets.
	volumes, err := tx.FindAllRecords("volumes", dbx.HashExp{"runner": runner.Id})
	if err != nil {
		return nil, err
	}
	for _, v := range volumes {
		s.Volumes = append(s.Volumes, api.Volume{
			ID:              v.Id,
			NamespaceID:     v.GetString("namespace"),
			SizeMB:          v.GetInt("size_mb"),
			ServiceID:       v.GetString("service"),
			DesiredState:    v.GetString("desired_state"),
			S3:              v.GetBool("s3"),
			Public:          v.GetBool("public"),
			CopyFrom:        v.GetString("copy_from"),
			RestoreSnapshot: v.GetString("restore_snapshot"),
		})
	}

	snapshots, err := tx.FindAllRecords("volume_snapshots", dbx.HashExp{"runner": runner.Id})
	if err != nil {
		return nil, err
	}
	for _, snapshot := range snapshots {
		for i := range s.Volumes {
			if s.Volumes[i].ID == snapshot.GetString("volume") {
				backup, err := backupForSnapshot(tx, snapshot)
				if err != nil {
					return nil, err
				}
				s.Volumes[i].Snapshots = append(s.Volumes[i].Snapshots, api.VolumeSnapshot{ID: snapshot.Id, DesiredState: snapshot.GetString("desired_state"), Status: snapshotCreationState(snapshot), Backup: backup})
			}
		}
	}
	if err := fillRepoState(tx, s, runner.Id); err != nil {
		return nil, err
	}
	if err := fillNamespaceKeys(tx, s); err != nil {
		return nil, err
	}
	if err := fillServiceDrops(tx, s, runner); err != nil {
		return nil, err
	}

	return s, nil
}

// fillRepoState tells the runner which repository datasets it holds, which caps to set,
// and which release datasets to destroy.
func fillRepoState(tx core.App, s *api.WatchResponse, runnerID string) error {
	// A checkout nothing mounts is destroyed once it is no longer the current release.
	// Doing it here retries a retirement that was missed when its cell was removed.
	if err := retireRunnerCheckouts(tx, runnerID); err != nil {
		return err
	}
	type info struct {
		ns   string
		tree string
		app  bool
	}
	services := map[string]info{}
	note := func(svc *core.Record, tree string) {
		cur := services[svc.Id]
		cur.ns = svc.GetString("namespace")
		if tree != "" {
			cur.tree = tree
		}
		if rtID := svc.GetString("runtime"); rtID != "" {
			if rt, err := tx.FindRecordById("runtimes", rtID); err == nil && rt.GetBool("application") {
				cur.app = true
				cur.tree = ""
			}
		}
		services[svc.Id] = cur
	}
	for _, c := range s.Cells {
		svc, err := tx.FindRecordById("services", c.ServiceID)
		if err != nil {
			continue
		}
		note(svc, c.TreeID)
	}
	rels, err := tx.FindRecordsByFilter("releases",
		"runner = {:r} && (dataset = 'drop' || status = 'queued' || status = 'checking_out' || status = 'building' || status = 'ready')",
		"", 0, 0, dbx.Params{"r": runnerID})
	if err != nil {
		return err
	}
	for _, rel := range rels {
		svc, err := tx.FindRecordById("services", rel.GetString("service"))
		if err != nil {
			continue
		}
		if rel.GetString("dataset") == "drop" {
			s.Drops = append(s.Drops, api.RepoDrop{ID: rel.Id, NamespaceID: svc.GetString("namespace"), ServiceID: svc.Id})
			note(svc, "")
			continue
		}
		switch rel.GetString("status") {
		case "queued", "checking_out", "building":
			note(svc, releaseTree(rel))
		case "ready":
			if svc.GetString("release") == rel.Id {
				note(svc, releaseTree(rel))
			}
		}
	}
	seen := map[string]bool{}
	for id, svc := range services {
		repo := api.Repo{NamespaceID: svc.ns, ServiceID: id, TreeID: svc.tree, Application: svc.app}
		if rec, err := tx.FindRecordById("services", id); err == nil && rec.GetString("parent") != "" {
			repo.GitStore = rec.GetString("parent")
		}
		if err := attachGitReset(tx, &repo, runnerID); err != nil {
			return err
		}
		s.Repos = append(s.Repos, repo)
		if svc.ns == "" || seen[svc.ns] {
			continue
		}
		seen[svc.ns] = true
		ns, err := tx.FindRecordById("namespaces", svc.ns)
		if err != nil {
			continue
		}
		limits := namespaceLimits(tx, ns)
		s.Quotas = append(s.Quotas, api.NamespaceQuota{
			NamespaceID: ns.Id, Bytes: repoQuotaBytes(limits.RepoQuotaMB),
			BuildSeconds: wholeInt64(limits.BuildSeconds), BuildBytes: repoQuotaBytes(limits.BuildMB),
		})
	}
	return nil
}

// attachGitReset tells this runner which generation the family's Git store should be at,
// and the family's build cache generation. The URL and secret travel only until this
// runner reports that generation fetched. Another runner keeps receiving them until it does.
func attachGitReset(tx core.App, repo *api.Repo, runnerID string) error {
	if repo.Application {
		return nil
	}
	rec, err := tx.FindRecordById("services", repo.ServiceID)
	if err != nil {
		return nil
	}
	root := familyRoot(tx, rec)
	repo.BuildCacheGeneration = int64(root.GetInt("build_cache_generation"))
	url, err := sealedValue(tx, root, "repo_url")
	if err != nil {
		return err
	}
	if url == "" {
		return nil
	}
	repo.GitGeneration = int64(root.GetInt("git_generation"))
	if repo.GitGeneration <= 0 || repo.GitGeneration <= runnerGitGeneration(root, runnerID) {
		return nil
	}
	repo.RepoURL = url
	var release api.Release
	if err := gitCredentials(tx, root, &release); err != nil {
		return err
	}
	repo.GitUsername, repo.GitPassword, repo.GitSSHKey = release.GitUsername, release.GitPassword, release.GitSSHKey
	family, err := familyMembers(tx, root.Id)
	if err != nil {
		return err
	}
	repo.FetchRefs = watchRefs(family)
	return nil
}

// runnerGitGeneration is the generation this runner has reported fetched. A missing
// entry means it has not fetched any reset.
func runnerGitGeneration(root *core.Record, runnerID string) int64 {
	gens := map[string]int64{}
	if err := root.UnmarshalJSONField("git_runner_generations", &gens); err != nil {
		return 0
	}
	return gens[runnerID]
}

func cellNetwork(app core.App, cell *core.Record) (*core.Record, netip.Prefix, bool) {
	id := cell.GetString("network")
	if id == "" {
		return nil, netip.Prefix{}, false
	}
	network, err := app.FindRecordById("networks", id)
	if err != nil {
		return nil, netip.Prefix{}, false
	}
	prefix, err := netip.ParsePrefix(network.GetString("ip_range"))
	return network, prefix, err == nil
}

// withBuild adds what a runner needs to build a release: the script, where to run it, the
// runtime to run it on, the service's environment (including that runtime's build_envs) and its tier's limits.
func withBuild(app core.App, release *api.Release, svc, rel *core.Record, script string) error {
	release.BuildScript = script
	release.RootDir = releaseRootDir(svc, rel)
	release.RuntimeVersion = rel.GetString("runtime_version")
	runtimeEnvs := map[string]string{}
	runtimeName := ""
	if v, err := app.FindRecordById("runtime_versions", release.RuntimeVersion); err == nil {
		if rt, err := app.FindRecordById("runtimes", v.GetString("runtime")); err == nil {
			_ = decodeField(rt, "envs", &runtimeEnvs)
			runtimeName = rt.GetString("name")
		}
	}
	tierEnvs := map[string]string{}
	if tier, err := app.FindRecordById("tiers", svc.GetString("tier")); err == nil {
		tierEnvs = tierRuntimeEnvs(tier, "build_envs", runtimeName)
		release.BuildResources = tierResources(tier)
	}
	env, err := serviceEnv(app, svc, rel, runtimeEnvs, tierEnvs, true)
	if err != nil {
		return err
	}
	release.BuildEnv = env
	release.BuildCacheGeneration = int64(familyRoot(app, svc).GetInt("build_cache_generation"))
	return nil
}

func releaseRootDir(svc, rel *core.Record) string {
	if root := rel.GetString("root_dir"); root != "" {
		return root
	}
	return svc.GetString("root_dir") // Releases created before root_dir was stored.
}

// networkDNS lists the healthy cells of every service in a network, across all runners.
func networkDNS(app core.App, network *core.Record) (api.NetworkDNS, error) {
	dns := api.NetworkDNS{ID: network.Id, Name: network.GetString("name"), Records: map[string][]string{}}
	cells, err := app.FindAllRecords("cells", dbx.HashExp{"network": network.Id, "desired_state": "running", "actual_state": "running"})
	if err != nil {
		return dns, err
	}
	names := map[string]string{}
	for _, c := range cells {
		if c.GetDateTime("ready_at").IsZero() || c.GetString("network_address") == "" {
			continue
		}
		id := c.GetString("service")
		if _, ok := names[id]; !ok {
			svc, err := app.FindRecordById("services", id)
			if err != nil {
				continue
			}
			names[id] = svc.GetString("name")
		}
		dns.Records[names[id]] = append(dns.Records[names[id]], c.GetString("network_address"))
	}
	for _, addrs := range dns.Records {
		slices.Sort(addrs)
	}
	return dns, nil
}

// rawJSON returns a JSON field as raw JSON, with null for an empty field.
func rawJSON(r *core.Record, field string) json.RawMessage {
	raw := r.GetString(field)
	if raw == "" {
		return json.RawMessage("null")
	}
	return json.RawMessage(raw)
}
