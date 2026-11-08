package platform

import (
	"context"
	"errors"
	"regexp"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"

	"angelcloud/backend/api"
	runnerv1 "angelcloud/backend/api/runner/v1"
)

// Repository checks. The backend never contacts repository hosts itself, so when a service's
// source is set or changed, a runner in the pool its checkouts will run in reads the repository
// with the service's Git secret (git ls-remote), the same way a checkout signs in. A wrong URL,
// missing credentials or a misspelled branch is then refused at once, in a checkout's words,
// instead of failing the first deploy.

const (
	// How long a check may take. A runner gives up just before, so its answer still arrives.
	gitProbeTimeout = 15 * time.Second
	// Checks per namespace per minute, so they can't be used to probe hosts in a loop.
	gitProbesPerMinute = 20
)

var (
	errGitProbeUnavailable = errors.New("no runner can check the repository")
	// A ref that's a full commit SHA can't be checked without fetching.
	fullCommitRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

type gitProbes struct {
	mu      sync.Mutex
	waiting map[string]gitProbeWait
	recent  map[string][]time.Time // namespace → its checks in the past minute
}

type gitProbeWait struct {
	runner string
	result chan api.GitProbeResult
}

// gitProbeFunc checks a repository.
type gitProbeFunc func(ctx context.Context, pool string, probe api.GitProbe) (api.GitProbeResult, error)

// newGitProbe gives a new Platform its repository check. Tests that don't exercise checks
// replace it with one that accepts every repository.
var newGitProbe = func(p *Platform) gitProbeFunc { return p.probeViaRunner }

// checkRepository checks that svc's repository can be read with its Git secret, and that ref
// is one of its branches or tags. The error is an API error to return as it is.
func (p *Platform) checkRepository(ctx context.Context, app core.App, svc *core.Record, repoURL, ref string) error {
	tier, err := app.FindRecordById("tiers", svc.GetString("tier"))
	if err != nil {
		return nil // validated with the record
	}
	probe := api.GitProbe{NamespaceID: svc.GetString("namespace"), RepoURL: repoURL, Ref: ref}
	var creds api.Release
	if err := gitCredentials(app, svc, &creds); err != nil {
		return err
	}
	probe.GitUsername, probe.GitPassword, probe.GitSSHKey = creds.GitUsername, creds.GitPassword, creds.GitSSHKey
	if !p.allowGitProbe(probe.NamespaceID, time.Now()) {
		return apis.NewTooManyRequestsError("Too many repository checks. Try again in a minute.", nil)
	}
	result, err := p.probeRepo(ctx, tierPool(app, tier), probe)
	switch {
	case errors.Is(err, errGitProbeUnavailable):
		return apis.NewApiError(503, "Repository checks are unavailable right now. Try again shortly.", nil)
	case err != nil:
		return err
	case !result.OK:
		return apis.NewBadRequestError(result.Message, nil)
	}
	return nil
}

func (p *Platform) allowGitProbe(namespaceID string, now time.Time) bool {
	h := &p.gitProbes
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.recent == nil {
		h.recent = map[string][]time.Time{}
	}
	kept := h.recent[namespaceID][:0]
	for _, t := range h.recent[namespaceID] {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) >= gitProbesPerMinute {
		h.recent[namespaceID] = kept
		return false
	}
	h.recent[namespaceID] = append(kept, now)
	return true
}

// probeViaRunner asks a connected runner of the pool to read the repository. With runners
// connected but none able to answer (an older build), the check is skipped: the first
// checkout still says what's wrong.
func (p *Platform) probeViaRunner(ctx context.Context, pool string, probe api.GitProbe) (api.GitProbeResult, error) {
	runners, err := p.app.FindAllRecords("runners", dbx.HashExp{"pool": pool, "status": "ready"})
	if err != nil {
		return api.GitProbeResult{}, err
	}
	var runnerID string
	connected := false
	for _, r := range runners {
		if !fresh(r) || !p.runnerConnected(r.Id) {
			continue
		}
		connected = true
		if p.runnerCan(r.Id, runnerv1.Capability_CAPABILITY_GIT_PROBE) {
			runnerID = r.Id
			break
		}
	}
	if !connected {
		return api.GitProbeResult{}, errGitProbeUnavailable
	}
	if runnerID == "" {
		p.app.Logger().Warn("repository check skipped: no runner in the pool supports it yet", "pool", pool)
		return api.GitProbeResult{OK: true}, nil
	}

	id := randomHex(16)
	wait := gitProbeWait{runner: runnerID, result: make(chan api.GitProbeResult, 1)}
	h := &p.gitProbes
	h.mu.Lock()
	if h.waiting == nil {
		h.waiting = map[string]gitProbeWait{}
	}
	h.waiting[id] = wait
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.waiting, id)
		h.mu.Unlock()
	}()

	ctx, cancel := context.WithTimeout(ctx, gitProbeTimeout+2*time.Second)
	defer cancel()
	err = p.runnerSrv.push(ctx, runnerID, &runnerv1.BackendToRunner{Body: &runnerv1.BackendToRunner_GitProbe{GitProbe: &runnerv1.GitProbe{
		RequestId: id, NamespaceId: probe.NamespaceID, RepoUrl: probe.RepoURL, Ref: probe.Ref,
		GitUsername: probe.GitUsername, GitPassword: probe.GitPassword, GitSshKey: probe.GitSSHKey,
	}}})
	if err != nil {
		return api.GitProbeResult{}, errGitProbeUnavailable
	}
	select {
	case res := <-wait.result:
		return res, nil
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return api.GitProbeResult{Message: "The repository host couldn't be reached."}, nil
		}
		return api.GitProbeResult{}, ctx.Err()
	}
}

// acceptGitProbeResult hands a runner's answer to the check waiting for it. An answer from a
// runner the check wasn't sent to is dropped.
func (p *Platform) acceptGitProbeResult(runnerID string, res *runnerv1.GitProbeResult) {
	h := &p.gitProbes
	h.mu.Lock()
	wait, ok := h.waiting[res.GetRequestId()]
	h.mu.Unlock()
	if !ok || wait.runner != runnerID {
		return
	}
	select {
	case wait.result <- api.GitProbeResult{OK: res.GetOk(), Message: res.GetMessage()}:
	default:
	}
}

// probeRef is what a check looks for: nothing for a full commit SHA, which only a fetch finds.
func probeRef(ref string) string {
	if fullCommitRe.MatchString(ref) {
		return ""
	}
	return ref
}
