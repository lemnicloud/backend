package platform

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

type githubPushEvent struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Deleted    bool   `json:"deleted"`
	Repository struct {
		ID            int64  `json:"id"`
		FullName      string `json:"full_name"`
		DefaultBranch string `json:"default_branch"`
	} `json:"repository"`
	Installation struct {
		ID int64 `json:"id"`
	} `json:"installation"`
}

func (p *Platform) receiveGitHubWebhook(e *core.RequestEvent) error {
	ip := "github|" + e.RealIP()
	if wait := p.githubFailures.wait(ip); wait > 0 {
		return tooManyWebhooks(e, wait)
	}
	raw, err := io.ReadAll(e.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return e.Error(http.StatusRequestEntityTooLarge, "The payload is too large.", nil)
		}
		return e.BadRequestError("The payload couldn't be read.", nil)
	}
	conf, err := githubApp(e.App)
	if err != nil {
		return apis.NewApiError(503, "GitHub isn't configured.", nil)
	}
	signature := strings.ToLower(strings.TrimSpace(e.Request.Header.Get("X-Hub-Signature-256")))
	mac := hmac.New(sha256.New, []byte(conf.WebhookSecret))
	mac.Write(raw)
	want := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if signature == "" || !hmac.Equal([]byte(want), []byte(signature)) {
		p.githubFailures.take(ip)
		return e.UnauthorizedError("Unauthorized.", nil)
	}
	event := e.Request.Header.Get("X-GitHub-Event")
	delivery := e.Request.Header.Get("X-GitHub-Delivery")
	switch event {
	case "ping":
		return e.JSON(200, map[string]any{"ok": true})
	case "push":
		if delivery == "" {
			return e.BadRequestError("Missing delivery ID.", nil)
		}
		return p.handleGitHubPush(e, delivery, raw)
	case "check_run":
		if delivery == "" {
			return e.BadRequestError("Missing delivery ID.", nil)
		}
		return p.handleGitHubCheckRun(e, delivery, raw)
	case "repository":
		return p.handleGitHubRepositoryEvent(e, raw)
	case "github_app_authorization":
		return p.handleGitHubAuthorizationEvent(e, raw)
	case "installation", "installation_repositories":
		p.app.Logger().Info("GitHub installation event", "event", event, "delivery", delivery)
		return e.JSON(200, map[string]any{"ok": true})
	default:
		return e.JSON(200, map[string]any{"ignored": "Event not handled."})
	}
}

func (p *Platform) handleGitHubPush(e *core.RequestEvent, delivery string, raw []byte) error {
	var push githubPushEvent
	if err := json.Unmarshal(raw, &push); err != nil {
		return e.BadRequestError("The push payload couldn't be read.", nil)
	}
	// A branch and a tag can share a name, so the kind of ref travels with the name.
	branch, kind := "", ""
	switch {
	case strings.HasPrefix(push.Ref, "refs/heads/"):
		branch, kind = strings.TrimPrefix(push.Ref, "refs/heads/"), "branch"
	case strings.HasPrefix(push.Ref, "refs/tags/"):
		branch, kind = strings.TrimPrefix(push.Ref, "refs/tags/"), "tag"
	}
	if kind == "" || push.Deleted || !commitSHA.MatchString(push.After) || strings.Trim(push.After, "0") == "" {
		return e.JSON(200, map[string]any{"ignored": "Not a branch or tag push."})
	}
	installation := strconv.FormatInt(push.Installation.ID, 10)
	repoID := strconv.FormatInt(push.Repository.ID, 10)
	// The installation limit only counts deliveries that would deploy something, so a burst of
	// pushes to branches no service follows can't use it up before a push that matters.
	rateLimited := func(recordRejected bool) error {
		wait := p.githubLimits.take(installation)
		if wait <= 0 {
			return nil
		}
		if recordRejected {
			p.recordGitHubRejected(e.App, delivery, "push", "", installation, repoID, branch, push.After, "Rate limited.")
		}
		e.Response.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+0.999)))
		return e.TooManyRequestsError("Too many requests. Try again later.", nil)
	}

	rows, _ := e.App.FindAllRecords("github_deliveries", dbx.HashExp{"delivery_id": delivery})
	perService := false
	rejected := 0
	for _, row := range rows {
		if row.GetString("service") != "" {
			perService = true
		}
		if row.GetString("outcome") == "rejected" {
			rejected++
		}
	}
	if len(rows) > 0 && rejected == 0 {
		return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
	}
	if perService {
		// A redelivery retries the rows that couldn't start. Over the limit, those rows
		// already record the delivery, so nothing is written.
		if err := rateLimited(false); err != nil {
			return err
		}
		var reset []string
		for _, row := range rows {
			if row.GetString("service") == "" {
				_ = e.App.Delete(row)
				continue
			}
			if row.GetString("outcome") != "rejected" {
				continue
			}
			if row.GetString("event") == "push" && p.newerGitHubPush(e.App, row) {
				row.Set("outcome", "ignored")
				row.Set("message", "A newer push has arrived since.")
				_ = e.App.Save(row)
				continue
			}
			if row.GetString("event") == "push" {
				row.Set("ref_kind", kind)
			}
			row.Set("outcome", "pending")
			row.Set("message", "")
			if err := e.App.Save(row); err != nil {
				return err
			}
			reset = append(reset, row.GetString("service"))
		}
		if len(reset) > 0 {
			p.wakeGitHub()
			return e.JSON(202, map[string]any{"services": reset})
		}
		return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
	}
	// Otherwise this is a new delivery, or one that was rate limited before any service was
	// matched; its empty-service row is replaced below.

	if err := p.syncGitHubRepository(e.App, push.Installation.ID, push.Repository.ID, push.Repository.FullName, push.Repository.DefaultBranch); err != nil {
		return err
	}
	services, err := e.App.FindAllRecords("services", dbx.NewExp(
		"git_provider = 'github' AND git_repo_id = {:r} AND git_installation = {:i} AND auto_deploy = true",
		dbx.Params{"r": repoID, "i": installation}))
	if err != nil {
		return err
	}
	var matched []*core.Record
	for _, service := range services {
		if githubPushMatches(service, branch, kind) {
			matched = append(matched, service)
		}
	}
	if len(matched) > 0 {
		if err := rateLimited(true); err != nil {
			return err
		}
	}
	var ids []string
	duplicate := false
	err = e.App.RunInTransaction(func(tx core.App) error {
		collection, err := tx.FindCollectionByNameOrId("github_deliveries")
		if err != nil {
			return err
		}
		// Re-check inside the transaction: a concurrent delivery of the same ID may have
		// committed between the check above and this insert. A rate-limited row with no
		// service is the only one this delivery may replace.
		existing, err := tx.FindAllRecords("github_deliveries", dbx.HashExp{"delivery_id": delivery})
		if err != nil {
			return err
		}
		for _, row := range existing {
			if row.GetString("service") != "" || row.GetString("outcome") != "rejected" {
				duplicate = true
				return nil
			}
		}
		for _, row := range existing {
			if err := tx.Delete(row); err != nil {
				return err
			}
		}
		if len(matched) == 0 {
			row := core.NewRecord(collection)
			row.Set("delivery_id", delivery)
			row.Set("event", "push")
			row.Set("installation", installation)
			row.Set("repo_id", repoID)
			row.Set("branch", branch)
			row.Set("ref_kind", kind)
			row.Set("commit", push.After)
			row.Set("outcome", "ignored")
			row.Set("message", "No service deploys this branch.")
			return tx.Save(row)
		}
		for _, service := range matched {
			row := core.NewRecord(collection)
			row.Set("delivery_id", delivery)
			row.Set("event", "push")
			row.Set("installation", installation)
			row.Set("repo_id", repoID)
			row.Set("branch", branch)
			row.Set("ref_kind", kind)
			row.Set("commit", push.After)
			row.Set("service", service.Id)
			row.Set("outcome", "pending")
			if err := tx.Save(row); err != nil {
				return err
			}
			ids = append(ids, service.Id)
		}
		return nil
	})
	if isGitHubUniqueViolation(err) {
		return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
	}
	if err != nil {
		return err
	}
	if duplicate {
		return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
	}
	if len(ids) == 0 {
		return e.JSON(200, map[string]any{"ignored": "No service deploys this branch."})
	}
	p.wakeGitHub()
	return e.JSON(202, map[string]any{"services": ids})
}

// githubRefKind is the kind of ref a GitHub service follows: "branch" (an empty ref follows
// the default branch), "tag", "commit", or "" while the backend hasn't resolved it on GitHub.
// git_resolved_ref counts only while it still names the service's ref.
func githubRefKind(service *core.Record) string {
	ref := service.GetString("ref")
	switch {
	case ref == "":
		return "branch"
	case fullCommitRe.MatchString(ref):
		return "commit"
	}
	switch service.GetString("git_resolved_ref") {
	case "refs/heads/" + ref:
		return "branch"
	case "refs/tags/" + ref:
		return "tag"
	}
	return ""
}

// githubPushMatches reports whether a push to a branch or tag (kind) called name is for the
// ref a service follows. A service whose ref isn't resolved yet matches by name; the deploy
// job resolves it on GitHub before deploying anything.
func githubPushMatches(service *core.Record, name, kind string) bool {
	if serviceRef(service) != name {
		return false
	}
	have := githubRefKind(service)
	return have == kind || have == ""
}

func (p *Platform) handleGitHubCheckRun(e *core.RequestEvent, delivery string, raw []byte) error {
	// Re-runs are handled in github_checks.go; other check-run actions are ours and ignored.
	return p.handleGitHubRerequest(e, delivery, raw)
}

func (p *Platform) handleGitHubRepositoryEvent(e *core.RequestEvent, raw []byte) error {
	var event struct {
		Action     string `json:"action"`
		Repository struct {
			ID            int64  `json:"id"`
			FullName      string `json:"full_name"`
			DefaultBranch string `json:"default_branch"`
		} `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return e.BadRequestError("The repository payload couldn't be read.", nil)
	}
	switch event.Action {
	case "renamed", "transferred", "edited":
		if event.Installation.ID > 0 {
			if err := p.syncGitHubRepository(e.App, event.Installation.ID, event.Repository.ID, event.Repository.FullName, event.Repository.DefaultBranch); err != nil {
				return err
			}
		}
	}
	return e.JSON(200, map[string]any{"ok": true})
}

func (p *Platform) handleGitHubAuthorizationEvent(e *core.RequestEvent, raw []byte) error {
	var event struct {
		Action string `json:"action"`
		Sender struct {
			ID int64 `json:"id"`
		} `json:"sender"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return e.BadRequestError("The authorization payload couldn't be read.", nil)
	}
	if event.Action != "revoked" {
		return e.JSON(200, map[string]any{"ok": true})
	}
	rows, err := e.App.FindAllRecords("github_connections", dbx.HashExp{"account_id": strconv.FormatInt(event.Sender.ID, 10)})
	if err != nil {
		return err
	}
	for _, row := range rows {
		row.Set("revoked_at", types.NowDateTime())
		row.Set("access_token", "")
		row.Set("refresh_token", "")
		if err := e.App.Save(row); err != nil {
			return err
		}
	}
	return e.JSON(200, map[string]any{"ok": true})
}

func (p *Platform) recordGitHubRejected(app core.App, delivery, event, service, installation, repoID, branch, commit, message string) {
	row, err := app.FindFirstRecordByFilter("github_deliveries", "delivery_id = {:d} && service = {:s}", dbx.Params{"d": delivery, "s": service})
	if err != nil {
		collection, err := app.FindCollectionByNameOrId("github_deliveries")
		if err != nil {
			return
		}
		row = core.NewRecord(collection)
		row.Set("delivery_id", delivery)
		row.Set("service", service)
	}
	row.Set("event", event)
	row.Set("outcome", "rejected")
	row.Set("message", message)
	if installation != "" {
		row.Set("installation", installation)
	}
	if repoID != "" {
		row.Set("repo_id", repoID)
	}
	if branch != "" {
		row.Set("branch", branch)
	}
	if commit != "" {
		row.Set("commit", commit)
	}
	_ = app.Save(row)
}

func isGitHubUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

func (p *Platform) newerGitHubPush(app core.App, row *core.Record) bool {
	rows, err := app.FindAllRecords("github_deliveries", dbx.HashExp{"service": row.GetString("service"), "event": "push"})
	if err != nil {
		return false
	}
	for _, other := range rows {
		if other.Id != row.Id && other.GetDateTime("created").Time().After(row.GetDateTime("created").Time()) {
			return true
		}
	}
	return false
}

// githubPushSuperseded reports whether this commit was deployed for the service before
// and a different commit has since taken over. Push payloads carry no timestamp and the
// delivery ID is unsigned, so a captured signed payload replayed under a fresh delivery
// ID would otherwise roll the service back; a genuine revert goes through a manual deploy.
func githubPushSuperseded(app core.App, service *core.Record, commit string) bool {
	if commit == "" {
		return false
	}
	currentID := service.GetString("release")
	if currentID == "" {
		return false
	}
	current, err := app.FindRecordById("releases", currentID)
	if err != nil {
		return false
	}
	currentCommit := pinnedCommit(current)
	if currentCommit == "" {
		currentCommit = current.GetString("commit_sha")
	}
	if currentCommit == "" || currentCommit == commit {
		return false
	}
	releases, err := app.FindAllRecords("releases", dbx.HashExp{"service": service.Id})
	if err != nil {
		return false
	}
	for _, rel := range releases {
		c := pinnedCommit(rel)
		if c == "" {
			c = rel.GetString("commit_sha")
		}
		if c == commit {
			return true
		}
	}
	return false
}

func (p *Platform) syncGitHubRepository(app core.App, installationID, repositoryID int64, fullName, defaultBranch string) error {
	services, err := app.FindAllRecords("services", dbx.NewExp(
		"git_provider = 'github' AND git_installation = {:i} AND git_repo_id = {:r}",
		dbx.Params{"i": strconv.FormatInt(installationID, 10), "r": strconv.FormatInt(repositoryID, 10)}))
	if err != nil {
		return err
	}
	return app.RunInTransaction(func(tx core.App) error {
		for _, service := range services {
			if service.GetString("git_repo") == fullName && service.GetString("git_default_branch") == defaultBranch {
				continue
			}
			service.Set("git_repo", fullName)
			service.Set("git_default_branch", defaultBranch)
			service.Set("repo_url", "https://github.com/"+fullName+".git")
			// SaveNoValidate: these backend-owned fields come from GitHub itself. A
			// default-branch rename onto a sibling's explicit ref would otherwise fail
			// family validation and wedge every rename webhook.
			if err := tx.SaveNoValidate(service); err != nil {
				return err
			}
		}
		return nil
	})
}

func (p *Platform) wakeGitHub() {
	select {
	case p.githubWake <- struct{}{}:
	default:
	}
}

func (p *Platform) runGitHubDeployJob(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		p.processGitHubDeliveries(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-p.githubWake:
		}
	}
}

func (p *Platform) processGitHubDeliveries(ctx context.Context) {
	rows, err := p.app.FindRecordsByFilter("github_deliveries", "outcome = 'pending'", "created", 100, 0)
	if err != nil {
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		p.deployGitHubDelivery(ctx, row.Id)
	}
	cutoff := types.NowDateTime().Add(-time.Hour)
	_, _ = p.app.DB().NewQuery("UPDATE github_deliveries SET outcome = 'rejected', message = 'Timed out waiting to deploy.' WHERE outcome = 'pending' AND created < {:c}").Bind(dbx.Params{"c": cutoff.String()}).Execute()
}

func (p *Platform) deployGitHubDelivery(ctx context.Context, id string) {
	row, err := p.app.FindRecordById("github_deliveries", id)
	if err != nil || row.GetString("outcome") != "pending" {
		return
	}
	serviceID := row.GetString("service")
	if serviceID == "" {
		row.Set("outcome", "ignored")
		row.Set("message", "No service matched this delivery.")
		_ = p.app.Save(row)
		return
	}
	service, err := p.app.FindRecordById("services", serviceID)
	if err != nil || service.GetString("git_provider") != "github" {
		row.Set("outcome", "ignored")
		row.Set("message", "The service no longer builds from GitHub.")
		_ = p.app.Save(row)
		return
	}
	if row.GetString("event") == "push" {
		if !service.GetBool("auto_deploy") {
			row.Set("outcome", "ignored")
			row.Set("message", "Automatic deploys are off for this service.")
			_ = p.app.Save(row)
			return
		}
		if p.newerGitHubPush(p.app, row) {
			row.Set("outcome", "ignored")
			row.Set("message", "A newer push has arrived since.")
			_ = p.app.Save(row)
			return
		}
		// A service saved before ref kinds were recorded (or a branch service) is resolved
		// now, so a tag can't deploy a service that follows the branch of that name, or the
		// other way round.
		if githubRefKind(service) == "" && serviceRef(service) == row.GetString("branch") {
			resolved, err := resolveGitHubRef(ctx, p.app, service)
			if errors.Is(err, errGitHubRefMissing) {
				row.Set("outcome", "ignored")
				row.Set("message", "The service's branch or tag wasn't found on GitHub.")
				_ = p.app.Save(row)
				return
			}
			if err != nil {
				row.Set("outcome", "rejected")
				row.Set("message", githubCredentialMessage(err))
				_ = p.app.Save(row)
				return
			}
			if err := saveGitHubResolvedRef(p.app, service, resolved); err != nil {
				p.app.Logger().Error("saving a GitHub service's resolved ref", "service", service.Id, "error", err)
				return
			}
		}
	}
	if err := prepareGitHubCloneToken(ctx, p.app, service); err != nil {
		row.Set("outcome", "rejected")
		row.Set("message", githubCredentialMessage(err))
		_ = p.app.Save(row)
		return
	}
	short := row.GetString("commit")
	if len(short) > 12 {
		short = short[:12]
	}
	message := "Deploying " + short + " from a push to " + row.GetString("branch")
	if row.GetString("event") == "check_run" {
		message = "Deploying " + short + " from a GitHub re-run"
	}
	err = p.app.RunInTransaction(func(tx core.App) error {
		row, err := tx.FindRecordById("github_deliveries", id)
		if err != nil || row.GetString("outcome") != "pending" {
			return nil
		}
		service, err := tx.FindRecordById("services", serviceID)
		if err != nil {
			return nil
		}
		// The service may have switched source or ref while this delivery sat pending;
		// it must still build from the repository and ref this push was for.
		if row.GetString("installation") != service.GetString("git_installation") ||
			row.GetString("repo_id") != service.GetString("git_repo_id") ||
			(row.GetString("event") == "push" && !githubDeliveryMatches(row, service)) {
			row.Set("outcome", "ignored")
			row.Set("message", "The service's source changed since this delivery.")
			return tx.Save(row)
		}
		if row.GetString("event") == "push" && githubPushSuperseded(tx, service, row.GetString("commit")) {
			row.Set("outcome", "ignored")
			row.Set("message", "This commit was superseded by a newer deploy. Deploy it manually to roll back.")
			return tx.Save(row)
		}
		if row.GetString("event") == "push" && commitDeployed(tx, service, row.GetString("commit")) {
			row.Set("outcome", "ignored")
			row.Set("message", "This commit is already deployed.")
			return tx.Save(row)
		}
		deployment, err := startDeploy(tx, service, deployOptions{Ref: row.GetString("commit"), Pinned: true, Message: message})
		var unmet *unmetEnvError
		switch {
		case errors.As(err, &unmet):
			row.Set("outcome", "rejected")
			row.Set("message", unmet.msg)
			return tx.Save(row)
		case errors.Is(err, errNoRuntime):
			row.Set("outcome", "rejected")
			row.Set("message", "The service's runtime isn't ready yet. Try again later.")
			return tx.Save(row)
		case errors.Is(err, errNoRunnerInPool):
			row.Set("outcome", "rejected")
			row.Set("message", "No capacity is available for this service right now. Try again later.")
			return tx.Save(row)
		case err != nil:
			return err
		}
		row.Set("deployment", deployment.Id)
		row.Set("outcome", "deployed")
		row.Set("message", message)
		if err := tx.Save(row); err != nil {
			return err
		}
		event := activityEvent{
			Namespace: service.GetString("namespace"), OperationKey: row.Id + ":deploy", Source: "github",
			Action: "deployment.requested", ActorKind: "webhook", ActorID: row.Id, ActorLabel: "GitHub",
			ResourceType: "service", ResourceID: service.Id, ResourceName: activityLabel(service),
			Result: "accepted", HTTPStatus: 202, Method: "POST", Route: "/api/github/webhook",
			Details: map[string]any{"deployment_id": deployment.Id, "commit": row.GetString("commit"), "branch": row.GetString("branch")},
		}
		return writeActivity(tx, event)
	})
	if err != nil {
		p.app.Logger().Error("deploying a GitHub delivery", "delivery", id, "error", err)
	}
}

// githubDeliveryMatches reports whether a push delivery is still for the ref the service
// follows: the same name and the same kind. A row recorded before kinds were is a branch push.
func githubDeliveryMatches(row, service *core.Record) bool {
	kind := cmp.Or(row.GetString("ref_kind"), "branch")
	return row.GetString("branch") == serviceRef(service) && githubRefKind(service) == kind
}

func githubCredentialMessage(err error) string {
	var apiErr *github.APIError
	if errors.As(err, &apiErr) && (apiErr.StatusCode == 403 || apiErr.StatusCode == 404) {
		return "The GitHub App installation can't read this repository. Reinstall the App or reconnect GitHub."
	}
	return "GitHub is unreachable right now. Try again shortly."
}

func pruneGitHubDeliveries(app core.App, now time.Time) error {
	cutoff, err := types.ParseDateTime(now.Add(-30 * 24 * time.Hour).UTC())
	if err != nil {
		return err
	}
	_, err = app.DB().Delete("github_deliveries", dbx.NewExp("created < {:c}", dbx.Params{"c": cutoff.String()})).Execute()
	return err
}
