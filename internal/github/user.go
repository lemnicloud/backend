package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Account is the GitHub account behind a user access token.
type Account struct {
	ID        int64  `json:"id"`
	Login     string `json:"login"`
	Type      string `json:"type"`
	AvatarURL string `json:"avatar_url"`
}

// User reads the account a user access token belongs to.
func User(ctx context.Context, token string) (Account, error) {
	var u Account
	if err := doJSON(ctx, http.MethodGet, APIBase+"/user", token, nil, &u); err != nil {
		return u, err
	}
	return u, nil
}

// Installation is one GitHub App installation visible to a user.
type Installation struct {
	ID                  int64   `json:"id"`
	Account             Account `json:"account"`
	RepositorySelection string  `json:"repository_selection"`
	HTMLURL             string  `json:"html_url"`
}

// Installations lists the installations a user token can see, up to 1,000. The bool
// reports whether GitHub holds more than the cap returned.
func Installations(ctx context.Context, token string) ([]Installation, bool, error) {
	var out []Installation
	truncated := false
	for page := 1; page <= 10; page++ {
		var res struct {
			TotalCount    int            `json:"total_count"`
			Installations []Installation `json:"installations"`
		}
		target := APIBase + "/user/installations?per_page=100&page=" + strconv.Itoa(page)
		if err := doJSON(ctx, http.MethodGet, target, token, nil, &res); err != nil {
			return nil, false, err
		}
		out = append(out, res.Installations...)
		if len(res.Installations) < 100 || len(out) >= res.TotalCount {
			break
		}
		if page == 10 {
			truncated = len(out) < res.TotalCount
		}
	}
	return out, truncated, nil
}

// Repository is the part of a GitHub repository this platform uses.
type Repository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"default_branch"`
}

// InstallationRepositories lists the repositories a user can read in one installation, up
// to 1,000. The bool reports whether the installation holds more than the cap returned.
func InstallationRepositories(ctx context.Context, token string, installationID int64) ([]Repository, bool, error) {
	var out []Repository
	truncated := false
	for page := 1; page <= 10; page++ {
		var res struct {
			TotalCount   int          `json:"total_count"`
			Repositories []Repository `json:"repositories"`
		}
		target := APIBase + "/user/installations/" + strconv.FormatInt(installationID, 10) + "/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := doJSON(ctx, http.MethodGet, target, token, nil, &res); err != nil {
			return nil, false, err
		}
		out = append(out, res.Repositories...)
		if len(res.Repositories) < 100 || len(out) >= res.TotalCount {
			break
		}
		if page == 10 {
			truncated = len(out) < res.TotalCount
		}
	}
	return out, truncated, nil
}

// RepositoryByID reads one repository with an installation token.
func RepositoryByID(ctx context.Context, token string, repositoryID int64) (Repository, error) {
	var r Repository
	target := APIBase + "/repositories/" + strconv.FormatInt(repositoryID, 10)
	if err := doJSON(ctx, http.MethodGet, target, token, nil, &r); err != nil {
		return r, err
	}
	return r, nil
}

// repoPath splits owner/name into escaped path segments.
func repoPath(fullName string) (string, error) {
	owner, name, ok := strings.Cut(fullName, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") {
		return "", errors.New("github: invalid repository name")
	}
	return url.PathEscape(owner) + "/" + url.PathEscape(name), nil
}

// refs lists branch or tag names, up to 1,000. The bool reports whether the last page
// came back full at the cap, so there may be more (exactly 1,000 names also reports true).
func refs(ctx context.Context, token, fullName, kind string) ([]string, bool, error) {
	path, err := repoPath(fullName)
	if err != nil {
		return nil, false, err
	}
	var out []string
	truncated := false
	for page := 1; page <= 10; page++ {
		var rows []struct {
			Name string `json:"name"`
		}
		target := fmt.Sprintf("%s/repos/%s/%s?per_page=100&page=%d", APIBase, path, kind, page)
		if err := doJSON(ctx, http.MethodGet, target, token, nil, &rows); err != nil {
			return nil, false, err
		}
		for _, row := range rows {
			out = append(out, row.Name)
		}
		if len(rows) < 100 {
			break
		}
		if page == 10 {
			truncated = true
		}
	}
	return out, truncated, nil
}

// Branches lists branch names, up to 1,000.
func Branches(ctx context.Context, token, fullName string) ([]string, bool, error) {
	return refs(ctx, token, fullName, "branches")
}

// Tags lists tag names, up to 1,000.
func Tags(ctx context.Context, token, fullName string) ([]string, bool, error) {
	return refs(ctx, token, fullName, "tags")
}

// BranchExists reports whether a branch exists.
func BranchExists(ctx context.Context, token, fullName, branch string) (bool, error) {
	path, err := repoPath(fullName)
	if err != nil {
		return false, err
	}
	target := fmt.Sprintf("%s/repos/%s/branches/%s", APIBase, path, url.PathEscape(branch))
	err = doJSON(ctx, http.MethodGet, target, token, nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}

// TagExists reports whether a tag exists.
func TagExists(ctx context.Context, token, fullName, tag string) (bool, error) {
	path, err := repoPath(fullName)
	if err != nil {
		return false, err
	}
	target := fmt.Sprintf("%s/repos/%s/git/ref/tags/%s", APIBase, path, url.PathEscape(tag))
	err = doJSON(ctx, http.MethodGet, target, token, nil, nil)
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
		return false, nil
	}
	return err == nil, err
}
