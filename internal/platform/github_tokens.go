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

// githubTokenEntry is one installation access token, scoped to a repository and a purpose.
type githubTokenEntry struct {
	value   string
	expires time.Time
}

// githubTokenCache keeps installation tokens in memory. The token never goes to a browser;
// the runner gets it only as a release snapshot's Git password. Entries are keyed by
// installation, repository and purpose (clone or checks); a per-key lock makes concurrent
// callers for one key wait for a single mint.
type githubTokenCache struct {
	mu     sync.Mutex
	tokens map[string]githubTokenEntry
	locks  map[string]*sync.Mutex
}

var githubTokens = &githubTokenCache{tokens: map[string]githubTokenEntry{}, locks: map[string]*sync.Mutex{}}

func githubTokenKey(installation, repository int64) string {
	return strconv.FormatInt(installation, 10) + "|" + strconv.FormatInt(repository, 10)
}

func githubPurposeKey(installation, repository int64, purpose string) string {
	return githubTokenKey(installation, repository) + "|" + purpose
}

func (c *githubTokenCache) keyLock(key string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	lock, ok := c.locks[key]
	if !ok {
		lock = &sync.Mutex{}
		c.locks[key] = lock
	}
	return lock
}

func (c *githubTokenCache) cached(cloneKey, purpose string) (string, bool) {
	key := cloneKey + "|" + purpose
	c.mu.Lock()
	entry, ok := c.tokens[key]
	c.mu.Unlock()
	if !ok || !entry.expires.After(time.Now().Add(30*time.Second)) {
		return "", false
	}
	return entry.value, true
}

func (c *githubTokenCache) cachedClone(installation, repository int64) (string, bool) {
	return c.cached(githubTokenKey(installation, repository), "clone")
}

func (c *githubTokenCache) pruneExpired() {
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	for key, entry := range c.tokens {
		if !entry.expires.After(now) {
			delete(c.tokens, key)
		}
	}
}

// mint returns a fresh token for one repository and purpose, minting when the cached one
// is within five minutes of expiry. A mint failure falls back to a still-usable token.
func (c *githubTokenCache) mint(ctx context.Context, conf githubAppConfig, installation, repository int64, purpose string, permissions map[string]string) (string, error) {
	key := githubPurposeKey(installation, repository, purpose)
	lock := c.keyLock(key)
	lock.Lock()
	defer lock.Unlock()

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
	token, err := client.MintInstallationToken(ctx, installation, repository, permissions)
	if err != nil {
		if ok && entry.expires.After(time.Now().Add(30*time.Second)) {
			return entry.value, nil
		}
		return "", err
	}
	c.mu.Lock()
	c.tokens[key] = githubTokenEntry{value: token.Value, expires: token.ExpiresAt}
	c.mu.Unlock()
	c.pruneExpired()
	return token.Value, nil
}

func clonePermissions() map[string]string { return map[string]string{"contents": "read"} }

func (c *githubTokenCache) mintClone(ctx context.Context, conf githubAppConfig, installation, repository int64) (string, error) {
	return c.mint(ctx, conf, installation, repository, "clone", clonePermissions())
}

func (c *githubTokenCache) mintChecks(ctx context.Context, conf githubAppConfig, installation, repository int64) (string, error) {
	return c.mint(ctx, conf, installation, repository, "checks", map[string]string{"checks": "write"})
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
	_, err = githubTokens.mintClone(ctx, conf, installation, repository)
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
	if _, err := githubTokens.mintClone(ctx, conf, installation, repository); err == nil {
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
		_, _ = githubTokens.mintClone(callCtx, conf, installation, repository)
		cancel()
	}
	p.resolveGitHubRefs(ctx)
}

// resolveGitHubRefs records whether each automatically deployed GitHub service follows a
// branch or a tag when that was never recorded, before a same-named ref can appear. A push
// for a service still unresolved is resolved by the deploy job instead.
func (p *Platform) resolveGitHubRefs(ctx context.Context) {
	services, err := p.app.FindAllRecords("services", dbx.NewExp("git_provider = 'github' AND auto_deploy = true AND ref != ''"))
	if err != nil {
		return
	}
	for _, service := range services {
		if ctx.Err() != nil {
			return
		}
		if githubRefKind(service) != "" {
			continue
		}
		callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		resolved, err := resolveGitHubRef(callCtx, p.app, service)
		cancel()
		if err != nil {
			continue
		}
		if err := saveGitHubResolvedRef(p.app, service, resolved); err != nil {
			p.app.Logger().Warn("saving a GitHub service's resolved ref", "service", service.Id, "error", err)
		}
	}
}
