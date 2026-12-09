package platform

import (
	"context"
	"strconv"
	"sync"
	"time"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// githubTokenEntry is one installation access token, scoped to a repository.
type githubTokenEntry struct {
	value   string
	expires time.Time
}

// githubTokenCache keeps installation tokens in memory. The token never goes to a browser;
// the runner gets it only as a release snapshot's Git password.
type githubTokenCache struct {
	mu     sync.Mutex
	tokens map[string]githubTokenEntry
}

var githubTokens = &githubTokenCache{tokens: map[string]githubTokenEntry{}}

func githubTokenKey(installation, repository int64) string {
	return strconv.FormatInt(installation, 10) + "|" + strconv.FormatInt(repository, 10)
}

func (c *githubTokenCache) cachedClone(installation, repository int64) (string, bool) {
	key := githubTokenKey(installation, repository)
	c.mu.Lock()
	entry, ok := c.tokens[key]
	c.mu.Unlock()
	if !ok || !entry.expires.After(time.Now().Add(30*time.Second)) {
		return "", false
	}
	return entry.value, true
}

func (c *githubTokenCache) mint(ctx context.Context, conf githubAppConfig, installation, repository int64) (string, error) {
	key := githubTokenKey(installation, repository)
	c.mu.Lock()
	entry, ok := c.tokens[key]
	c.mu.Unlock()
	if ok && entry.expires.After(time.Now().Add(5*time.Minute)) {
		return entry.value, nil
	}
	client, err := github.NewApp(conf.AppID, conf.PrivateKey)
	if err != nil {
		return "", err
	}
	token, err := client.MintInstallationToken(ctx, installation, repository, map[string]string{"contents": "read"})
	if err != nil {
		if ok && entry.expires.After(time.Now().Add(30*time.Second)) {
			return entry.value, nil
		}
		return "", err
	}
	c.mu.Lock()
	c.tokens[key] = githubTokenEntry{value: token.Value, expires: token.ExpiresAt}
	c.mu.Unlock()
	return token.Value, nil
}

// prepareGitHubCloneToken mints before a transaction. It is safe to call for Git services.
func prepareGitHubCloneToken(ctx context.Context, app core.App, service *core.Record) error {
	if service.GetString("git_provider") != "github" {
		return nil
	}
	installation, err := parseGitHubID(service.GetString("git_installation"))
	if err != nil {
		return errGitHubReconnect
	}
	repository, err := parseGitHubID(service.GetString("git_repo_id"))
	if err != nil {
		return errGitHubReconnect
	}
	conf, err := githubApp(app)
	if err != nil {
		return err
	}
	_, err = githubTokens.mint(ctx, conf, installation, repository)
	return err
}

// warmGitHubCloneToken runs in a goroutine when a snapshot found no cached token.
func warmGitHubCloneToken(app core.App, installation, repository int64) {
	conf, err := githubApp(app)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := githubTokens.mint(ctx, conf, installation, repository); err == nil {
		_ = bumpRevision(app)
	}
}

// runGitHubTokenWarmer keeps one clone token per GitHub repository fresh, so a runner that
// reconnects after the token's hour gets a usable one in its next snapshot.
func (p *Platform) runGitHubTokenWarmer(ctx context.Context) {
	ticker := time.NewTicker(10 * time.Minute)
	defer ticker.Stop()
	for {
		p.warmGitHubTokens(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (p *Platform) warmGitHubTokens(ctx context.Context) {
	conf, err := githubApp(p.app)
	if err != nil {
		return
	}
	services, err := p.app.FindAllRecords("services", dbx.NewExp("git_provider = 'github' AND release != ''"))
	if err != nil {
		return
	}
	seen := map[string]bool{}
	for _, service := range services {
		if ctx.Err() != nil {
			return
		}
		installation, repository, err := githubServiceIDs(service)
		if err != nil {
			continue
		}
		key := githubTokenKey(installation, repository)
		if seen[key] {
			continue
		}
		seen[key] = true
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		_, _ = githubTokens.mint(callCtx, conf, installation, repository)
		cancel()
	}
}
