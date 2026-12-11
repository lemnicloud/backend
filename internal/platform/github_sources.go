package platform

import (
	"context"
	"errors"
	"sort"
	"strconv"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

type githubRepositoryView struct {
	ID            string `json:"id"`
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
}

type githubInstallationView struct {
	ID           string                 `json:"id"`
	AccountLogin string                 `json:"account_login"`
	AccountType  string                 `json:"account_type"`
	AvatarURL    string                 `json:"avatar_url"`
	Truncated    bool                   `json:"truncated"`
	Repositories []githubRepositoryView `json:"repositories"`
	seen         map[int64]bool
}

type githubRepoAccess struct {
	Installation github.Installation
	Repository   github.Repository
	UserToken    string
	Connection   *core.Record
}

func (p *Platform) listGitHubRepositories(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	ctx := e.Request.Context()
	installations := map[int64]*githubInstallationView{}
	var lastErr error
	for _, connection := range liveGitHubConnections(e.App, ns.Id) {
		token, err := githubUserToken(ctx, e.App, connection)
		if err != nil {
			if !errors.Is(err, errGitHubReconnect) {
				lastErr = err
			}
			continue
		}
		list, installationsTruncated, err := github.Installations(ctx, token)
		if githubUnauthorized(err) {
			token, err = githubUserTokenForce(ctx, e.App, connection)
			if err == nil {
				list, installationsTruncated, err = github.Installations(ctx, token)
			}
		}
		if githubUnauthorized(err) {
			revokeGitHubConnection(e.App, connection)
			continue
		}
		if err != nil {
			if !errors.Is(err, errGitHubReconnect) {
				lastErr = err
			}
			continue
		}
		for _, installation := range list {
			view := installations[installation.ID]
			if view == nil {
				view = &githubInstallationView{
					ID: strconv.FormatInt(installation.ID, 10), AccountLogin: installation.Account.Login,
					AccountType: installation.Account.Type, AvatarURL: installation.Account.AvatarURL,
					Truncated:    installationsTruncated,
					Repositories: []githubRepositoryView{}, seen: map[int64]bool{},
				}
				installations[installation.ID] = view
			}
			repos, reposTruncated, err := github.InstallationRepositories(ctx, token, installation.ID)
			if githubUnauthorized(err) {
				token, err = githubUserTokenForce(ctx, e.App, connection)
				if err == nil {
					repos, reposTruncated, err = github.InstallationRepositories(ctx, token, installation.ID)
				}
			}
			if githubUnauthorized(err) {
				revokeGitHubConnection(e.App, connection)
				continue
			}
			if err != nil {
				if !errors.Is(err, errGitHubReconnect) {
					lastErr = err
				}
				continue
			}
			if reposTruncated {
				view.Truncated = true
			}
			for _, repo := range repos {
				if view.seen[repo.ID] {
					continue
				}
				view.seen[repo.ID] = true
				view.Repositories = append(view.Repositories, githubRepositoryView{
					ID: strconv.FormatInt(repo.ID, 10), FullName: repo.FullName,
					Private: repo.Private, DefaultBranch: repo.DefaultBranch,
				})
			}
		}
	}
	if len(installations) == 0 && lastErr != nil {
		return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
	}
	out := make([]*githubInstallationView, 0, len(installations))
	for _, view := range installations {
		sort.Slice(view.Repositories, func(i, j int) bool { return view.Repositories[i].FullName < view.Repositories[j].FullName })
		out = append(out, view)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AccountLogin != out[j].AccountLogin {
			return out[i].AccountLogin < out[j].AccountLogin
		}
		return out[i].ID < out[j].ID
	})
	return e.JSON(200, map[string]any{"installations": out})
}

func (p *Platform) listGitHubRefs(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	repoID, err := strconv.ParseInt(e.Request.PathValue("repoId"), 10, 64)
	if err != nil || repoID <= 0 {
		return e.NotFoundError("Repository not found.", nil)
	}
	ctx := e.Request.Context()
	access, err := p.githubRepoAccess(ctx, e.App, ns.Id, 0, repoID)
	if err != nil {
		return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
	}
	if access == nil {
		return e.NotFoundError("Repository not found.", nil)
	}
	withToken := func(fn func(string) ([]string, bool, error)) ([]string, bool, error) {
		out, truncated, err := fn(access.UserToken)
		if githubUnauthorized(err) {
			token, refreshErr := githubUserTokenForce(ctx, e.App, access.Connection)
			if refreshErr != nil {
				return nil, false, refreshErr
			}
			access.UserToken = token
			out, truncated, err = fn(token)
		}
		if githubUnauthorized(err) {
			revokeGitHubConnection(e.App, access.Connection)
			return nil, false, errGitHubReconnect
		}
		return out, truncated, err
	}
	branches, branchesTruncated, err := withToken(func(token string) ([]string, bool, error) {
		return github.Branches(ctx, token, access.Repository.FullName)
	})
	if err != nil {
		return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
	}
	tags, tagsTruncated, err := withToken(func(token string) ([]string, bool, error) {
		return github.Tags(ctx, token, access.Repository.FullName)
	})
	if err != nil {
		return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
	}
	return e.JSON(200, map[string]any{
		"default_branch": access.Repository.DefaultBranch,
		"branches":       branches,
		"tags":           tags,
		"truncated":      branchesTruncated || tagsTruncated,
	})
}

// githubRepoAccess finds a repository in an installation a live namespace connection can read.
// installationID 0 accepts any installation. A nil access with a nil error means no connection
// could see it.
func (p *Platform) githubRepoAccess(ctx context.Context, app core.App, namespaceID string, installationID, repositoryID int64) (*githubRepoAccess, error) {
	var lastErr error
	for _, connection := range liveGitHubConnections(app, namespaceID) {
		token, err := githubUserToken(ctx, app, connection)
		if err != nil {
			if !errors.Is(err, errGitHubReconnect) {
				lastErr = err
			}
			continue
		}
		list, _, err := github.Installations(ctx, token)
		if githubUnauthorized(err) {
			token, err = githubUserTokenForce(ctx, app, connection)
			if err == nil {
				list, _, err = github.Installations(ctx, token)
			}
		}
		if githubUnauthorized(err) {
			revokeGitHubConnection(app, connection)
			continue
		}
		if err != nil {
			if !errors.Is(err, errGitHubReconnect) {
				lastErr = err
			}
			continue
		}
		for _, installation := range list {
			if installationID > 0 && installation.ID != installationID {
				continue
			}
			repos, _, err := github.InstallationRepositories(ctx, token, installation.ID)
			if githubUnauthorized(err) {
				token, err = githubUserTokenForce(ctx, app, connection)
				if err == nil {
					repos, _, err = github.InstallationRepositories(ctx, token, installation.ID)
				}
			}
			if githubUnauthorized(err) {
				revokeGitHubConnection(app, connection)
				continue
			}
			if err != nil {
				if !errors.Is(err, errGitHubReconnect) {
					lastErr = err
				}
				continue
			}
			for _, repo := range repos {
				if repo.ID == repositoryID {
					return &githubRepoAccess{Installation: installation, Repository: repo, UserToken: token, Connection: connection}, nil
				}
			}
		}
	}
	return nil, lastErr
}

func gitProviderOf(record *core.Record) string {
	if provider := record.GetString("git_provider"); provider != "" {
		return provider
	}
	return "git"
}

func githubCredentialError(err error) error {
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == 403 || apiErr.StatusCode == 404) {
		return apis.NewBadRequestError("The GitHub App installation can't read this repository. Reinstall the App or reconnect GitHub.", nil)
	}
	return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
}

// checkGitHubSource validates a GitHub service and writes the fields GitHub owns.
func (p *Platform) checkGitHubSource(ctx context.Context, app core.App, r, orig *core.Record) error {
	if orig != nil {
		if r.GetString("git_installation") == orig.GetString("git_installation") &&
			r.GetString("git_repo_id") == orig.GetString("git_repo_id") &&
			r.GetString("ref") == orig.GetString("ref") {
			r.Set("git_repo", orig.GetString("git_repo"))
			r.Set("git_default_branch", orig.GetString("git_default_branch"))
			// Always re-derive the URL: a caller-supplied repo_url must never survive on a
			// GitHub service, or the clone token could be sent to another host.
			r.Set("repo_url", "https://github.com/"+orig.GetString("git_repo")+".git")
			r.Set("git_secret", "")
			r.Set("git_resolved_ref", orig.GetString("git_resolved_ref"))
			return nil
		}
	}
	installation, err := parseGitHubID(r.GetString("git_installation"))
	if err != nil {
		return apis.NewBadRequestError("Choose a GitHub repository.", nil)
	}
	repositoryID, err := parseGitHubID(r.GetString("git_repo_id"))
	if err != nil {
		return apis.NewBadRequestError("Choose a GitHub repository.", nil)
	}
	access, err := p.githubRepoAccess(ctx, app, r.GetString("namespace"), installation, repositoryID)
	if err != nil {
		return apis.NewApiError(503, "GitHub is unreachable right now. Try again shortly.", nil)
	}
	if access == nil {
		return apis.NewBadRequestError("This repository isn't available to this namespace. Connect a GitHub account that can read it.", nil)
	}
	conf, err := githubApp(app)
	if err != nil {
		return apis.NewApiError(503, "GitHub isn't configured by the operator.", nil)
	}
	token, err := githubTokens.mintClone(ctx, conf, installation, repositoryID)
	if err != nil {
		return githubCredentialError(err)
	}
	repo, err := github.RepositoryByID(ctx, token, repositoryID)
	if err != nil {
		return githubCredentialError(err)
	}
	r.Set("git_repo", repo.FullName)
	r.Set("git_default_branch", repo.DefaultBranch)
	r.Set("repo_url", "https://github.com/"+repo.FullName+".git")
	r.Set("git_secret", "")
	// Record whether the ref is a branch or a tag: a push matches only the kind followed.
	ref := r.GetString("ref")
	resolved := ""
	if ref != "" && !fullCommitRe.MatchString(ref) {
		resolved, err = githubFullRef(ctx, token, repo.FullName, ref)
		if errors.Is(err, errGitHubRefMissing) {
			return apis.NewBadRequestError("Branch or tag \""+ref+"\" wasn't found in "+repo.FullName+".", nil)
		}
		if err != nil {
			return githubCredentialError(err)
		}
	}
	r.Set("git_resolved_ref", resolved)
	if err := p.checkRepository(ctx, app, r, r.GetString("repo_url"), probeRef(serviceRef(r))); err != nil {
		return err
	}
	// Only once this save is known good: keep every service on this repository in step,
	// including a family's other members.
	return p.syncGitHubRepository(app, installation, repositoryID, repo.FullName, repo.DefaultBranch)
}

var errGitHubRefMissing = errors.New("github: ref not found")

// githubFullRef finds whether ref is a branch or a tag of the repository and returns its full
// name. A branch wins when both exist, as it always has when a source is checked.
func githubFullRef(ctx context.Context, token, repo, ref string) (string, error) {
	exists, err := github.BranchExists(ctx, token, repo, ref)
	if err != nil {
		return "", err
	}
	if exists {
		return "refs/heads/" + ref, nil
	}
	exists, err = github.TagExists(ctx, token, repo, ref)
	if err != nil {
		return "", err
	}
	if exists {
		return "refs/tags/" + ref, nil
	}
	return "", errGitHubRefMissing
}

// resolveGitHubRef resolves a service's ref on GitHub with a clone token. It is for services
// whose ref kind was never recorded (saved before kinds were, or created as a branch), and
// must not run inside a transaction.
func resolveGitHubRef(ctx context.Context, app core.App, service *core.Record) (string, error) {
	installation, repository, err := githubServiceIDs(service)
	if err != nil {
		return "", errGitHubReconnect
	}
	conf, err := githubApp(app)
	if err != nil {
		return "", err
	}
	token, err := githubTokens.mintClone(ctx, conf, installation, repository)
	if err != nil {
		return "", err
	}
	return githubFullRef(ctx, token, service.GetString("git_repo"), service.GetString("ref"))
}

// saveGitHubResolvedRef stores a resolved ref, only while the service still follows that ref.
// It writes the column directly: the field is backend-owned and the save must not re-run the
// source checks.
func saveGitHubResolvedRef(app core.App, service *core.Record, resolved string) error {
	_, err := app.DB().NewQuery("UPDATE services SET git_resolved_ref = {:v} WHERE id = {:id} AND ref = {:ref}").
		Bind(dbx.Params{"v": resolved, "id": service.Id, "ref": service.GetString("ref")}).Execute()
	if err == nil {
		service.Set("git_resolved_ref", resolved)
	}
	return err
}
