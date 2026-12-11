package platform

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
	"angelcloud/backend/internal/migrations"
	"angelcloud/backend/internal/platformkey"
)

// Branches: a service that deploys another Git branch of its parent's repository. A parent and
// its branches always build from the same repository, with the parent's Git secret, and no two
// of them deploy the same ref. See docs/branches.md.

const sameRepositoryMessage = "A service and its branches build from the same repository."

func (p *Platform) bindBranches() {
	// Setting or changing a service's source checks the repository first.
	p.app.OnRecordCreateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		if err := p.checkServiceSource(e.Request.Context(), e.App, e.Record, nil, false); err != nil {
			return err
		}
		return e.Next()
	})
	p.app.OnRecordUpdateRequest("services").BindFunc(func(e *core.RecordRequestEvent) error {
		// A switch to GitHub turns automatic deploys on unless the request said otherwise,
		// the same supplied-field pattern runtime_updates uses for stay_current.
		autoDeploySupplied := false
		if info, err := e.RequestInfo(); err == nil {
			_, autoDeploySupplied = info.Body["auto_deploy"]
		}
		if err := p.checkServiceSource(e.Request.Context(), e.App, e.Record, e.Record.Original(), autoDeploySupplied); err != nil {
			return err
		}
		return e.Next()
	})

	p.app.OnRecordValidate("services").BindFunc(func(e *core.RecordEvent) error {
		if err := validateFamily(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})

	p.app.OnRecordUpdate("services").BindFunc(func(e *core.RecordEvent) error {
		r, orig := e.Record, e.Record.Original()
		// Whether a new ref exists is unknown until the next fetch.
		if r.GetString("ref") != orig.GetString("ref") {
			r.Set("ref_missing_since", "")
		}
		secretChanged := r.GetString("parent") == "" && r.GetString("git_secret") != orig.GetString("git_secret")
		if err := e.Next(); err != nil {
			return err
		}
		if !secretChanged {
			return nil
		}
		// A branch signs in with its parent's Git secret, so it follows the parent's.
		branches, err := e.App.FindAllRecords("services", dbx.HashExp{"parent": r.Id})
		if err != nil {
			return err
		}
		for _, b := range branches {
			b.Set("git_secret", r.GetString("git_secret"))
			if err := e.App.Save(b); err != nil {
				return err
			}
		}
		return nil
	})

	p.app.OnRecordDelete("services").BindFunc(func(e *core.RecordEvent) error {
		if n, _ := e.App.CountRecords("services", dbx.HashExp{"parent": e.Record.Id}); n > 0 {
			return apis.NewBadRequestError("Delete this service's branches first.", nil)
		}
		return e.Next()
	})
}

// validateFamily enforces what ties a branch to its parent, and that names never change.
func validateFamily(app core.App, r *core.Record) error {
	if !r.IsNew() {
		orig := r.Original()
		if r.GetString("name") != orig.GetString("name") {
			return validation.Errors{"name": validation.NewError("validation_immutable", "A service's name can't be changed.")}
		}
		if r.GetString("parent") != orig.GetString("parent") {
			return validation.Errors{"parent": validation.NewError("validation_immutable", "A branch's parent can't be changed.")}
		}
	}
	// A service's name leaves room for its branches' names; a branch's can take the whole label.
	if r.IsNew() && r.GetString("parent") == "" && len(r.GetString("name")) > migrations.ServiceNameMax {
		return validation.Errors{"name": validation.NewError("validation_max_text_constraint", fmt.Sprintf("Use at most %d characters.", migrations.ServiceNameMax))}
	}
	repoURL, err := sealedValue(app, r, "repo_url")
	if err != nil {
		return err
	}
	if id := r.GetString("parent"); id != "" {
		parent, err := app.FindRecordById("services", id)
		if err != nil || parent.GetString("namespace") != r.GetString("namespace") {
			return validation.Errors{"parent": validation.NewError("validation_parent", "Pick a service in this namespace.")}
		}
		if parent.GetString("parent") != "" {
			return validation.Errors{"parent": validation.NewError("validation_parent", "A branch can't have branches.")}
		}
		parentRepo, err := sealedValue(app, parent, "repo_url")
		if err != nil {
			return err
		}
		if parentRepo == "" {
			return validation.Errors{"parent": validation.NewError("validation_parent", "Only services built from a repository can have branches.")}
		}
		if r.IsNew() {
			prefix := parent.GetString("name") + "-"
			if !strings.HasPrefix(r.GetString("name"), prefix) || len(r.GetString("name")) == len(prefix) {
				return validation.Errors{"name": validation.NewError("validation_branch_name", "A branch's name starts with "+prefix+".")}
			}
		}
		if gitProviderOf(r) == "github" {
			if gitProviderOf(parent) != "github" ||
				parent.GetString("git_installation") != r.GetString("git_installation") ||
				parent.GetString("git_repo_id") != r.GetString("git_repo_id") {
				return validation.Errors{"git_repo_id": validation.NewError("validation_same_repository", sameRepositoryMessage)}
			}
		} else if gitProviderOf(parent) == "github" || repoURL != parentRepo || r.GetString("git_secret") != parent.GetString("git_secret") {
			return validation.Errors{"repo_url": validation.NewError("validation_same_repository", sameRepositoryMessage)}
		}
	} else if !r.IsNew() {
		origRepo, err := sealedValue(app, r.Original(), "repo_url")
		if err != nil {
			return err
		}
		if gitProviderOf(r) == "github" {
			// A rename may change the derived URL; the stable identity is the installation and repository ID.
			if r.GetString("git_installation") != r.Original().GetString("git_installation") ||
				r.GetString("git_repo_id") != r.Original().GetString("git_repo_id") {
				if n, _ := app.CountRecords("services", dbx.HashExp{"parent": r.Id}); n > 0 {
					return validation.Errors{"git_repo_id": validation.NewError("validation_same_repository", sameRepositoryMessage)}
				}
			}
		} else if repoURL != origRepo {
			if n, _ := app.CountRecords("services", dbx.HashExp{"parent": r.Id}); n > 0 {
				return validation.Errors{"repo_url": validation.NewError("validation_same_repository", sameRepositoryMessage)}
			}
		}
	}

	// No two services in a family deploy the same ref. The comparison is on the effective
	// ref, so a GitHub default-branch change onto a sibling's ref is caught too.
	if repoURL == "" || (!r.IsNew() && serviceRef(r) == serviceRef(r.Original())) {
		return nil
	}
	root := cmp.Or(r.GetString("parent"), r.Id)
	if root == "" {
		return nil // a new service has no family yet
	}
	family, err := familyMembers(app, root)
	if err != nil {
		return err
	}
	ref := serviceRef(r)
	for _, m := range family {
		if m.Id != r.Id && serviceRef(m) == ref {
			return validation.Errors{"ref": validation.NewError("validation_family_ref", "This Git branch is already deployed by "+m.GetString("name")+".")}
		}
	}
	return nil
}

// serviceRef is the branch, tag or commit a service builds from. GitHub services with an
// empty ref follow the repository's default branch.
func serviceRef(svc *core.Record) string {
	if ref := svc.GetString("ref"); ref != "" {
		return ref
	}
	if svc.GetString("git_provider") == "github" {
		return cmp.Or(svc.GetString("git_default_branch"), "master")
	}
	return "master"
}

// familyMembers is a parent and its branches.
func familyMembers(app core.App, rootID string) ([]*core.Record, error) {
	root, err := app.FindRecordById("services", rootID)
	if err != nil {
		return nil, nil
	}
	branches, err := app.FindAllRecords("services", dbx.HashExp{"parent": rootID})
	if err != nil {
		return nil, err
	}
	return append([]*core.Record{root}, branches...), nil
}

// familyRoot is the service whose repository settings a service's checkouts use: its parent
// for a branch, or itself.
func familyRoot(app core.App, svc *core.Record) *core.Record {
	if id := svc.GetString("parent"); id != "" {
		if parent, err := app.FindRecordById("services", id); err == nil {
			return parent
		}
	}
	return svc
}

// watchRefs are the branches a family deploys: what a fetch into its store reports on. A ref
// that's a commit SHA isn't a branch, so it's left out.
func watchRefs(family []*core.Record) []string {
	var refs []string
	for _, m := range family {
		if ref := probeRef(serviceRef(m)); ref != "" && !slices.Contains(refs, ref) {
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs)
	return refs
}

// sourceIdentityChanged reports whether the repository itself, rather than its ref or
// credentials, changes. GitHub identifies a repository by installation and ID; Git by URL.
func sourceIdentityChanged(app core.App, r, orig *core.Record) (bool, error) {
	if gitProviderOf(r) != gitProviderOf(orig) {
		return true, nil
	}
	if gitProviderOf(r) == "github" {
		return r.GetString("git_installation") != orig.GetString("git_installation") ||
			r.GetString("git_repo_id") != orig.GetString("git_repo_id"), nil
	}
	current, err := sealedValue(app, r, "repo_url")
	if err != nil {
		return false, err
	}
	previous, err := sealedValue(app, orig, "repo_url")
	if err != nil {
		return false, err
	}
	return current != previous, nil
}

// checkServiceSource checks the repository when a Git service is created, or its repository,
// ref or Git secret changes. Anything the record's own validation refuses is left to it.
func (p *Platform) checkServiceSource(ctx context.Context, app core.App, r, orig *core.Record, autoDeploySupplied bool) error {
	if rt, err := app.FindRecordById("runtimes", r.GetString("runtime")); err == nil && rt.GetBool("application") {
		return nil
	}
	if orig != nil {
		changed, err := sourceIdentityChanged(app, r, orig)
		if err != nil {
			return err
		}
		if changed {
			if r.GetString("parent") != "" {
				return apis.NewBadRequestError("A branch keeps its parent's repository source.", nil)
			}
			branches, err := app.CountRecords("services", dbx.HashExp{"parent": r.Id})
			if err != nil {
				return err
			}
			if branches > 0 {
				return apis.NewBadRequestError("Delete this service's branches before changing its repository source.", nil)
			}
			active, err := app.CountRecords("deployments", dbx.HashExp{"service": r.Id, "status": []any{"pending", "checking_out", "building", "rolling_out"}})
			if err != nil {
				return err
			}
			if active > 0 {
				return apis.NewBadRequestError("Wait for the current deploy to finish before changing the repository source.", nil)
			}
			// A new source means a fresh checkout and build cache. Runners see the generation
			// bump and fetch the new repository instead of reusing the old store.
			r.Set("git_generation", r.GetInt("git_generation")+1)
			r.Set("build_cache_generation", r.GetInt("build_cache_generation")+1)
			r.Set("git_reset_error", "")
			r.Set("ref_missing_since", "")
			if gitProviderOf(r) == "github" && gitProviderOf(orig) != "github" && !autoDeploySupplied {
				r.Set("auto_deploy", true)
			}
		}
	}
	if gitProviderOf(r) == "github" {
		return p.checkGitHubSource(ctx, app, r, orig)
	}
	// A Git service never keeps GitHub fields or automatic deploys.
	r.Set("git_installation", "")
	r.Set("git_repo_id", "")
	r.Set("git_repo", "")
	r.Set("git_default_branch", "")
	r.Set("git_resolved_ref", "")
	r.Set("auto_deploy", false)
	repoURL, err := sealedValue(app, r, "repo_url")
	if err != nil || repoURL == "" || repoURLKind(repoURL) == "" || repoURLCredentials(repoURL) {
		return nil
	}
	if orig != nil {
		origRepo, err := sealedValue(app, orig, "repo_url")
		if err == nil && origRepo == repoURL && orig.GetString("ref") == r.GetString("ref") && orig.GetString("git_secret") == r.GetString("git_secret") {
			return nil
		}
	}
	if gitSecretProblem(app, r, false) != "" {
		return nil
	}
	return p.checkRepository(ctx, app, r, repoURL, probeRef(serviceRef(r)))
}

// noteFamilyRefs records, after a fetch into a family's store, which of its services' branches
// the repository has. A missing one is flagged from the first fetch that misses it, and the
// flag clears when one finds it again.
func noteFamilyRefs(app core.App, rel *core.Record, s api.ReleaseStatus) error {
	if !s.RefsChecked {
		return nil
	}
	svc, err := app.FindRecordById("services", rel.GetString("service"))
	if err != nil {
		return nil
	}
	family, err := familyMembers(app, familyRoot(app, svc).Id)
	if err != nil {
		return err
	}
	now := types.NowDateTime()
	for _, m := range family {
		ref := probeRef(serviceRef(m))
		if ref == "" {
			continue
		}
		if err := setRefMissing(app, m, slices.Contains(s.MissingRefs, ref), now); err != nil {
			return err
		}
	}
	return nil
}

// setRefMissing flags or clears a service's missing Git branch. The flag isn't desired state,
// so it doesn't wake runners.
func setRefMissing(app core.App, svc *core.Record, missing bool, now types.DateTime) error {
	flagged := !svc.GetDateTime("ref_missing_since").IsZero()
	if missing == flagged {
		return nil
	}
	if missing {
		svc.Set("ref_missing_since", now)
	} else {
		svc.Set("ref_missing_since", "")
	}
	return app.SaveNoValidate(svc)
}

type branchRequest struct {
	Name        string                  `json:"name"`
	Ref         string                  `json:"ref"`
	Tier        string                  `json:"tier"`
	Env         *[]envVarInput          `json:"env"`
	Volumes     map[string]branchVolume `json:"volumes"`
	JoinNetwork bool                    `json:"join_network"`
}

// branchVolume says how a branch gets its own volume for one of its parent's.
type branchVolume struct {
	Data   string `json:"data"` // "empty" (the default) or "copy"
	SizeMB int    `json:"size_mb"`
	Name   string `json:"name"`
}

// Fields a branch takes from its parent when it's created. Everything else starts afresh.
var branchCopiedFields = []string{"namespace", "type", "git_secret", "git_provider", "git_installation", "git_repo_id", "git_repo", "git_default_branch", "auto_deploy", "root_dir", "runtime", "entrypoint",
	"build_script", "compiled", "target_binary", "port", "additional_ports", "tier", "edge_configs", "stay_current"}

// resetRepository empties the family's Git store. The runner downloads the current
// branches again. A branch resets the same store as its parent. Running cells are left alone.
func (p *Platform) resetRepository(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	root := familyRoot(e.App, svc)
	if err := prepareGitHubCloneToken(e.Request.Context(), e.App, root); err != nil {
		return githubCredentialError(err)
	}
	url, err := sealedValue(e.App, root, "repo_url")
	if err != nil {
		return err
	}
	if url == "" {
		return e.BadRequestError("Only a service built from a repository can be reset.", nil)
	}
	root.Set("git_generation", root.GetInt("git_generation")+1)
	root.Set("git_reset_error", "")
	if err := e.App.SaveNoValidate(root); err != nil {
		return err
	}
	return e.NoContent(204)
}

// applyGitGeneration records the generation one runner has fetched for a family's Git store.
// A generation the service did not ask for is ignored. An error leaves that runner uncounted
// and keeps the reason for the service's owner. Other runners are untouched.
func applyGitGeneration(app core.App, runnerID, serviceID string, generation int64, resetErr string) error {
	if generation <= 0 || runnerID == "" {
		return nil
	}
	if len(resetErr) > 300 {
		resetErr = resetErr[:300]
	}
	root, err := app.FindRecordById("services", serviceID)
	if err != nil {
		return apis.NewNotFoundError("Not found.", nil)
	}
	root = familyRoot(app, root)
	members, err := familyMembers(app, root.Id)
	if err != nil {
		return err
	}
	held := false
	for _, m := range members {
		rels, err := app.FindRecordsByFilter("releases", "runner = {:r} && service = {:s}", "", 1, 0, dbx.Params{"r": runnerID, "s": m.Id})
		if err != nil {
			return err
		}
		if len(rels) > 0 {
			held = true
			break
		}
	}
	if !held {
		return apis.NewNotFoundError("Not found.", nil)
	}
	if generation > int64(root.GetInt("git_generation")) {
		return nil
	}
	if resetErr != "" {
		if root.GetString("git_reset_error") == resetErr {
			return nil
		}
		root.Set("git_reset_error", resetErr)
		return app.SaveNoValidate(root)
	}
	gens := map[string]int64{}
	_ = root.UnmarshalJSONField("git_runner_generations", &gens)
	if gens[runnerID] >= generation && root.GetString("git_reset_error") == "" {
		return nil
	}
	gens[runnerID] = generation
	root.Set("git_runner_generations", gens)
	root.Set("git_reset_error", "")
	return app.SaveNoValidate(root)
}

// clearBuildCache increments the family parent's cache generation. The next build
// recreates the cache. A branch clears the same cache as its parent.
func (p *Platform) clearBuildCache(e *core.RequestEvent) error {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	root := familyRoot(e.App, svc)
	root.Set("build_cache_generation", root.GetInt("build_cache_generation")+1)
	if err := e.App.SaveNoValidate(root); err != nil {
		return err
	}
	return e.NoContent(204)
}

// createBranch makes a branch of a service, with its own variables and volumes, and deploys it.
func (p *Platform) createBranch(e *core.RequestEvent) error {
	parent, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return e.NotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", parent.GetString("namespace"))
	if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
		return e.NotFoundError("Service not found.", nil)
	}
	var req branchRequest
	if err := e.BindBody(&req); err != nil {
		return e.BadRequestError("Invalid body.", nil)
	}
	if parent.GetString("parent") != "" {
		return e.BadRequestError("A branch can't have branches.", nil)
	}
	repoURL, err := sealedValue(e.App, parent, "repo_url")
	if err != nil {
		return err
	}
	if repoURL == "" {
		return e.BadRequestError("Only services built from a repository can have branches.", nil)
	}
	prefix := parent.GetString("name") + "-"
	req.Name = strings.TrimSpace(req.Name)
	if !strings.HasPrefix(req.Name, prefix) || len(req.Name) == len(prefix) {
		return e.BadRequestError("A branch's name starts with "+prefix+".", nil)
	}
	suffix := strings.TrimPrefix(req.Name, prefix)
	req.Ref = strings.TrimSpace(req.Ref)
	if req.Ref == "" {
		return e.BadRequestError("Enter the Git branch to deploy.", nil)
	}
	if req.JoinNetwork && parent.GetString("network") == "" {
		return e.BadRequestError("This service isn't in a network, so its branch can't join one.", nil)
	}

	vols, err := branchVolumes(e.App, p, parent, req.Volumes, suffix)
	if err != nil {
		return err
	}
	if len(vols) > 0 && !e.HasSuperuserAuth() {
		if err := refuseVolumeOnEmptyBalance(e.App, parent.GetString("namespace")); err != nil {
			return err
		}
	}
	vars, immutable, err := branchEnv(e.App, parent, req.Env)
	if err != nil {
		return err
	}

	col, err := e.App.FindCollectionByNameOrId("services")
	if err != nil {
		return err
	}
	branch := core.NewRecord(col)
	for _, f := range branchCopiedFields {
		branch.Set(f, parent.Get(f))
	}
	branch.Set("name", req.Name)
	branch.Set("parent", parent.Id)
	branch.Set("repo_url", repoURL)
	branch.Set("ref", req.Ref)
	branch.Set("desired_state", "running")
	branch.Set("cell_count", 1)
	if tier := strings.TrimSpace(req.Tier); tier != "" {
		branch.Set("tier", tier)
	}
	if err := branchVolumeTier(e.App, parent, branch); err != nil {
		return err
	}
	if req.JoinNetwork {
		branch.Set("network", parent.GetString("network"))
	}
	// Refuse a taken name, a ref already deployed in the family and the like before reaching
	// for a runner.
	if err := e.App.Validate(branch); err != nil {
		return e.BadRequestError(validationMessage(err), nil)
	}
	if err := prepareGitHubCloneToken(e.Request.Context(), e.App, branch); err != nil {
		return githubCredentialError(err)
	}
	if branch.GetString("git_provider") == "github" && githubRefKind(branch) == "" {
		// Best effort: a branch whose ref can't be resolved now is resolved by the push
		// that first matches it.
		if resolved, err := resolveGitHubRef(e.Request.Context(), e.App, branch); err == nil {
			branch.Set("git_resolved_ref", resolved)
		}
	}
	if err := p.checkRepository(e.Request.Context(), e.App, branch, repoURL, probeRef(req.Ref)); err != nil {
		return err
	}

	return activityTransaction(e, func() error {
		current, err := e.App.FindRecordById("services", parent.Id)
		if err != nil {
			return e.NotFoundError("Service not found.", nil)
		}
		ns, err := e.App.FindRecordById("namespaces", current.GetString("namespace"))
		if err != nil || !canAccess(e.App, e.Auth, ns, "writers") {
			return e.NotFoundError("Service not found.", nil)
		}
		if !reflect.DeepEqual(current.FieldsData(), parent.FieldsData()) {
			return e.Error(409, "The parent service changed while checking the repository. Refresh and retry.", nil)
		}
		err = e.App.RunInTransaction(func(tx core.App) error {
			if err := tx.Save(branch); err != nil {
				return err
			}
			if msg := unmetRequiredInputs(tx, branch, vars); msg != "" {
				return apis.NewBadRequestError(msg, nil)
			}
			if msg := envSizeProblem(tx, branch, vars); msg != "" {
				return apis.NewBadRequestError(msg, nil)
			}
			if err := seedEnv(tx, branch, vars, immutable); err != nil {
				return err
			}
			volCol, err := tx.FindCollectionByNameOrId("volumes")
			if err != nil {
				return err
			}
			for _, v := range vols {
				rec := core.NewRecord(volCol)
				rec.Set("namespace", branch.GetString("namespace"))
				rec.Set("pool", v.source.GetString("pool"))
				rec.Set("runner", v.source.GetString("runner")) // a volume never moves, so the branch runs there
				rec.Set("name", v.name)
				rec.Set("size_mb", v.sizeMB)
				rec.Set("service", branch.Id)
				rec.Set("mount_path", v.source.GetString("mount_path"))
				if v.copy {
					rec.Set("copy_from", v.source.Id)
				}
				if err := tx.Save(rec); err != nil {
					return err
				}
			}
			return nil
		})
		var apiErr *router.ApiError
		switch {
		case errors.As(err, &apiErr):
			return err
		case err != nil:
			var verrs validation.Errors
			if errors.As(err, &verrs) {
				return e.BadRequestError(validationMessage(err), nil)
			}
			return err
		}

		out := map[string]any{"service": branch}
		dep, err := startDeploy(e.App, branch, deployOptions{CreatedBy: principalUserID(e.Auth)})
		if err != nil {
			// The branch exists either way; its page says why it isn't deploying.
			out["deploy_error"] = deployErrorMessage(err)
		} else {
			out["deployment"] = dep
		}
		return e.JSON(200, out)
	})
}

// deployErrorMessage is what the console says when a deploy can't start.
func deployErrorMessage(err error) string {
	var unmet *unmetEnvError
	switch {
	case errors.As(err, &unmet):
		return unmet.msg
	case errors.Is(err, errNoRuntime):
		return "The service's runtime isn't built for this pool yet."
	case errors.Is(err, errNoRunnerInPool):
		return "No runner is available in the tier's pool."
	}
	return "The deploy couldn't start. Deploy again from the service's page."
}

// validationMessage is the first field message in a validation error, or a general one.
func validationMessage(err error) string {
	var verrs validation.Errors
	if errors.As(err, &verrs) {
		keys := make([]string, 0, len(verrs))
		for k := range verrs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if verrs[k] != nil {
				return verrs[k].Error()
			}
		}
	}
	return "Check the branch's settings."
}

type plannedVolume struct {
	source *core.Record
	name   string
	sizeMB int
	copy   bool
}

// branchVolumeTier refuses a tier on other machines when the parent has volumes. Those
// volumes are created on the parent's runner, so the branch has to run there.
func branchVolumeTier(app core.App, parent, branch *core.Record) error {
	if branch.GetString("tier") == parent.GetString("tier") {
		return nil
	}
	n, err := app.CountRecords("volumes", dbx.HashExp{"service": parent.Id, "desired_state": "present"})
	if err != nil || n == 0 {
		return err
	}
	chosen, err := app.FindRecordById("tiers", branch.GetString("tier"))
	if err != nil {
		return nil
	}
	current, err := app.FindRecordById("tiers", parent.GetString("tier"))
	if err != nil {
		return nil
	}
	if tierPool(app, chosen) != tierPool(app, current) {
		return apis.NewBadRequestError("The branch's volumes are created on the same machines as its parent's. Pick a tier in a group on those machines.", nil)
	}
	return nil
}

// branchVolumes plans a branch's own volume for each of its parent's: empty, or a copy of the
// parent volume's files, at the size asked for.
func branchVolumes(app core.App, p *Platform, parent *core.Record, specs map[string]branchVolume, suffix string) ([]plannedVolume, error) {
	sources, err := app.FindAllRecords("volumes", dbx.HashExp{"service": parent.Id, "desired_state": "present"})
	if err != nil {
		return nil, err
	}
	byID := map[string]*core.Record{}
	for _, v := range sources {
		byID[v.Id] = v
	}
	for id := range specs {
		if byID[id] == nil {
			return nil, apis.NewBadRequestError("Choose among "+parent.GetString("name")+"'s volumes.", nil)
		}
	}
	slices.SortFunc(sources, func(a, b *core.Record) int {
		return strings.Compare(a.GetString("mount_path"), b.GetString("mount_path"))
	})
	var out []plannedVolume
	for _, src := range sources {
		spec := specs[src.Id]
		plan := plannedVolume{source: src, name: cmp.Or(strings.TrimSpace(spec.Name), src.GetString("name")+"-"+suffix), sizeMB: cmp.Or(spec.SizeMB, src.GetInt("size_mb"))}
		switch spec.Data {
		case "", "empty":
		case "copy":
			plan.copy = true
		default:
			return nil, apis.NewBadRequestError("Choose empty or copied data for "+src.GetString("name")+".", nil)
		}
		if plan.sizeMB < 1 {
			return nil, apis.NewBadRequestError("Enter a size for the volume "+plan.name+".", nil)
		}
		if plan.copy {
			if src.GetString("status") != "ready" {
				return nil, apis.NewBadRequestError("The volume "+src.GetString("name")+" isn't ready, so its data can't be copied yet.", nil)
			}
			// Copies contain live files, so snapshot-retained blocks do not increase their minimum size.
			liveBytes := max(0, src.GetInt("used_bytes")-src.GetInt("snapshot_used_bytes"))
			floor := int((liveBytes+1<<20-1)>>20) + volumeShrinkMarginMB
			if plan.sizeMB < floor {
				return nil, apis.NewBadRequestError(fmt.Sprintf("A copy of %s needs at least %s: it stores %s.",
					src.GetString("name"), formatMB(floor), formatMB(floor-volumeShrinkMarginMB)), nil)
			}
			if !p.runnerCan(src.GetString("runner"), runnerv1.Capability_CAPABILITY_VOLUME_COPY) {
				return nil, apis.NewApiError(503, "The data in "+src.GetString("name")+" can't be copied right now. Try again shortly.", nil)
			}
		}
		out = append(out, plan)
	}
	return out, nil
}

// branchEnv is the variables a branch starts with: the parent's, as edited. A variable sent
// without a value keeps the parent's, a secret one included, so its value is never shown. The
// second result is the keys whose variables are immutable.
func branchEnv(app core.App, parent *core.Record, edits *[]envVarInput) ([]envVarInput, map[string]bool, error) {
	rows, values, err := envValues(app, parent)
	if err != nil {
		return nil, nil, err
	}
	byKey := map[string]*core.Record{}
	for _, r := range rows {
		byKey[r.GetString("key")] = r
	}
	var vars []envVarInput
	if edits == nil {
		for _, r := range rows {
			value := values[r.GetString("key")]
			vars = append(vars, envVarInput{Key: r.GetString("key"), Value: &value, Secret: r.GetBool("secret"), Stage: recordEnvStage(r)})
		}
	} else {
		vars = slices.Clone(*edits)
	}
	required, msg := serviceRequiredEnvs(app, parent)
	if msg != "" {
		return nil, nil, apis.NewBadRequestError(msg, nil)
	}
	immutable := map[string]bool{}
	seen := map[string]bool{}
	for i, v := range vars {
		if msg := checkEnvKey(v.Key); msg != "" {
			return nil, nil, apis.NewBadRequestError(msg, nil)
		}
		if seen[v.Key] {
			return nil, nil, apis.NewBadRequestError(v.Key+" is set twice.", nil)
		}
		seen[v.Key] = true
		if v.Stage != "" && v.Stage != envStageRun && v.Stage != envStageBuild {
			return nil, nil, apis.NewBadRequestError(v.Key+" must be used at run or at build.", nil)
		}
		from := byKey[v.Key]
		if v.Value == nil {
			if from == nil {
				return nil, nil, apis.NewBadRequestError(v.Key+" needs a value.", nil)
			}
			value := values[v.Key]
			vars[i].Value = &value
		}
		if len(*vars[i].Value) > maxEnvValueBytes {
			return nil, nil, apis.NewBadRequestError(fmt.Sprintf("%s can be up to %d KB.", v.Key, maxEnvValueBytes>>10), nil)
		}
		vars[i].Stage = inputEnvStage(v, from)
		if from != nil && envImmutable(from, required) {
			if *vars[i].Value != values[v.Key] || v.Secret != from.GetBool("secret") || vars[i].Stage != recordEnvStage(from) {
				return nil, nil, apis.NewBadRequestError(v.Key+" can't be changed after the service is created.", nil)
			}
			immutable[v.Key] = true
		}
		if required[v.Key].Immutable {
			immutable[v.Key] = true
		}
	}
	return vars, immutable, nil
}

// seedEnv saves a new branch's variables. Each is sealed for the branch, so a value copied from
// the parent is decrypted only here, in the backend.
func seedEnv(tx core.App, branch *core.Record, vars []envVarInput, immutable map[string]bool) error {
	if len(vars) == 0 {
		return nil
	}
	aead, err := envCipher(tx, branch.GetString("namespace"))
	if err != nil {
		return err
	}
	col, err := tx.FindCollectionByNameOrId("env_vars")
	if err != nil {
		return err
	}
	for _, v := range vars {
		sealed, err := platformkey.SealEnv(aead, branch.GetString("namespace"), branch.Id, v.Key, *v.Value)
		if err != nil {
			return err
		}
		r := core.NewRecord(col)
		r.Set("service", branch.Id)
		r.Set("namespace", branch.GetString("namespace"))
		r.Set("key", v.Key)
		r.Set("secret", v.Secret)
		r.Set("stage", v.Stage)
		r.Set("immutable", immutable[v.Key])
		r.Set("ciphertext", sealed)
		if err := tx.Save(r); err != nil {
			return err
		}
	}
	return nil
}
