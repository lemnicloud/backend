package platform

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// bindGitHubChecks follows deployments and releases into GitHub check runs. Everything here is
// best-effort: a GitHub failure is logged, never allowed to fail a deploy.
func (p *Platform) bindGitHubChecks() {
	p.app.OnRecordAfterCreateSuccess("deployments").BindFunc(func(e *core.RecordEvent) error {
		p.queueGitHubCheck(e.Record.Id)
		return e.Next()
	})
	p.app.OnRecordAfterUpdateSuccess("deployments").BindFunc(func(e *core.RecordEvent) error {
		orig := e.Record.Original()
		if e.Record.GetString("status") != orig.GetString("status") ||
			e.Record.GetBool("superseded") != orig.GetBool("superseded") {
			p.queueGitHubCheck(e.Record.Id)
		}
		return e.Next()
	})
	p.app.OnRecordAfterUpdateSuccess("releases").BindFunc(func(e *core.RecordEvent) error {
		if e.Record.Original().GetString("commit_sha") == "" && e.Record.GetString("commit_sha") != "" {
			deployments, err := e.App.FindAllRecords("deployments", dbx.HashExp{"release": e.Record.Id})
			if err == nil {
				for _, deployment := range deployments {
					p.queueGitHubCheck(deployment.Id)
				}
			}
		}
		return e.Next()
	})
	// A service delete cascades into its deployments, so their check runs would otherwise stay
	// in progress on GitHub forever. Capture the check data before the delete and cancel after
	// it commits: GitHub is never called inside the delete transaction.
	p.app.OnRecordDelete("services").BindFunc(func(e *core.RecordEvent) error {
		if pending, ok := githubChecksForDeletion(e.App, e.Record); ok {
			p.githubCheckPending.Store(e.Record.Id, pending)
		}
		return e.Next()
	})
	p.app.OnRecordAfterDeleteSuccess("services").BindFunc(func(e *core.RecordEvent) error {
		if pending, ok := p.githubCheckPending.LoadAndDelete(e.Record.Id); ok {
			// In the background: a slow GitHub must not hold up the delete request.
			p.githubBackground.Add(1)
			go func() {
				defer p.githubBackground.Done()
				p.cancelGitHubChecks(p.app, pending.(githubCheckCancellation))
			}()
		}
		return e.Next()
	})
	p.app.OnRecordAfterDeleteError("services").BindFunc(func(e *core.RecordErrorEvent) error {
		p.githubCheckPending.Delete(e.Record.Id)
		return e.Next()
	})
}

type githubCheckCancellation struct {
	serviceID    string
	serviceName  string
	repo         string
	installation int64
	repository   int64
	runs         []int64
}

// githubChecksForDeletion collects the in-progress check runs of a service about to be deleted.
func githubChecksForDeletion(app core.App, service *core.Record) (githubCheckCancellation, bool) {
	if service.GetString("git_provider") != "github" || service.GetString("git_repo") == "" {
		return githubCheckCancellation{}, false
	}
	deployments, err := app.FindAllRecords("deployments", dbx.NewExp("service = {:s} AND github_check_run_id != ''", dbx.Params{"s": service.Id}))
	if err != nil {
		return githubCheckCancellation{}, false
	}
	var runs []int64
	for _, deployment := range deployments {
		if state := deployment.GetString("github_check_state"); state != "in_progress" && state != "queued" {
			continue
		}
		runID, err := strconv.ParseInt(deployment.GetString("github_check_run_id"), 10, 64)
		if err == nil {
			runs = append(runs, runID)
		}
	}
	if len(runs) == 0 {
		return githubCheckCancellation{}, false
	}
	installation, repository, err := githubServiceIDs(service)
	if err != nil {
		return githubCheckCancellation{}, false
	}
	return githubCheckCancellation{
		serviceID: service.Id, serviceName: service.GetString("name"), repo: service.GetString("git_repo"),
		installation: installation, repository: repository, runs: runs,
	}, true
}

// cancelGitHubChecks completes the checks of a deleted service. It is best-effort: a GitHub
// failure only leaves the check as it was, never blocks the delete.
func (p *Platform) cancelGitHubChecks(app core.App, pending githubCheckCancellation) {
	conf, err := githubApp(app)
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	token, err := githubTokens.mintChecks(ctx, conf, pending.installation, pending.repository)
	if err != nil {
		app.Logger().Warn("minting a GitHub check token for a deleted service", "service", pending.serviceID, "error", err)
		return
	}
	for _, runID := range pending.runs {
		if err := github.UpdateCheckRun(ctx, token, pending.repo, runID, githubServiceDeletedUpdate(pending.serviceName)); err != nil {
			app.Logger().Warn("cancelling a GitHub check for a deleted service", "service", pending.serviceID, "run", runID, "error", err)
		}
	}
}

func githubServiceDeletedUpdate(serviceName string) github.CheckRunUpdate {
	return github.CheckRunUpdate{
		Status:      "completed",
		Conclusion:  "cancelled",
		CompletedAt: time.Now().UTC().Format(time.RFC3339),
		Output: github.CheckOutput{
			Title:   "Service deleted",
			Summary: fmt.Sprintf("The `%s` service was deleted, so this deploy was cancelled.", serviceName),
		},
	}
}

func (p *Platform) queueGitHubCheck(id string) {
	select {
	case p.githubCheckWake <- id:
	default:
	}
}

func (p *Platform) runGitHubChecks(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case id := <-p.githubCheckWake:
			p.reconcileGitHubCheck(ctx, id)
		case <-ticker.C:
			p.sweepGitHubChecks(ctx)
		}
	}
}

// githubCheckSweepPages bounds a sweep to the newest 2,000 qualifying deployments.
const githubCheckSweepPages, githubCheckSweepPage = 10, 200

// sweepGitHubChecks reconciles recent deployments of GitHub services itself. It runs on the
// goroutine that drains the wake channel, so queueing them there would drop all but the
// channel's buffer.
func (p *Platform) sweepGitHubChecks(ctx context.Context) {
	cutoff := types.NowDateTime().Add(-24 * time.Hour)
	for page := 0; page < githubCheckSweepPages; page++ {
		ids, err := githubCheckSweepIDs(p.app, cutoff, page)
		if err != nil || len(ids) == 0 {
			return
		}
		for _, id := range ids {
			if ctx.Err() != nil {
				return
			}
			p.reconcileGitHubCheck(ctx, id)
		}
		if len(ids) < githubCheckSweepPage {
			return
		}
	}
}

// githubCheckSweepIDs is one page of recent deploys of GitHub services, newest first.
func githubCheckSweepIDs(app core.App, cutoff types.DateTime, page int) ([]string, error) {
	var ids []string
	err := app.DB().Select("d.id").From("deployments d").
		InnerJoin("services s", dbx.NewExp("s.id = d.service")).
		Where(dbx.NewExp("s.git_provider = 'github' AND d.kind = 'deploy' AND d.created > {:c}", dbx.Params{"c": cutoff.String()})).
		OrderBy("d.created DESC", "d.id DESC").
		Limit(githubCheckSweepPage).Offset(int64(page * githubCheckSweepPage)).
		Column(&ids)
	return ids, err
}

func (p *Platform) reconcileGitHubCheck(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	deployment, err := p.app.FindRecordById("deployments", id)
	if err != nil {
		return
	}
	service, err := p.app.FindRecordById("services", deployment.GetString("service"))
	if err != nil || service.GetString("git_provider") != "github" {
		return
	}
	if deployment.GetString("kind") != "deploy" {
		return
	}
	release, err := p.app.FindRecordById("releases", deployment.GetString("release"))
	if err != nil || release.GetString("reason") != "deploy" {
		return
	}
	commit := pinnedCommit(release)
	if commit == "" {
		commit = release.GetString("commit_sha")
	}
	if commit == "" {
		return
	}
	wanted := ""
	switch deployment.GetString("status") {
	case "pending", "checking_out", "building", "rolling_out":
		wanted = "in_progress"
	case "succeeded":
		wanted = "success"
	case "failed":
		if deployment.GetBool("superseded") {
			wanted = "cancelled"
		} else {
			wanted = "failure"
		}
	}
	if wanted == "" || deployment.GetString("github_check_state") == wanted {
		return
	}
	installation, repoID, err := githubServiceIDs(service)
	if err != nil {
		return
	}
	conf, err := githubApp(p.app)
	if err != nil {
		return
	}
	token, err := githubTokens.mintChecks(ctx, conf, installation, repoID)
	if err != nil {
		p.app.Logger().Warn("minting a GitHub check token", "deployment", id, "error", err)
		return
	}
	output := githubCheckOutput(service, commit, wanted)
	detailsURL := githubCheckDetailsURL(p.app, conf, service)
	name := "angelbase/" + service.GetString("name")
	started := deployment.GetDateTime("created").Time().UTC().Format(time.RFC3339)
	idHex := deployment.GetString("github_check_run_id")
	if idHex == "" {
		// A previous create may have succeeded while its state save failed; adopt that
		// check instead of creating a duplicate.
		if existingID, found, lookupErr := github.FindCheckRunByExternalID(ctx, token, service.GetString("git_repo"), commit, deployment.Id); lookupErr == nil && found {
			idHex = strconv.FormatInt(existingID, 10)
		} else if lookupErr != nil {
			p.app.Logger().Warn("looking up an existing GitHub check", "deployment", id, "error", lookupErr)
			return
		}
	}
	if idHex == "" {
		request := github.CheckRunRequest{
			Name: name, HeadSHA: commit, ExternalID: deployment.Id, DetailsURL: detailsURL,
			StartedAt: started, Output: output,
		}
		request.Status = "in_progress"
		if wanted != "in_progress" {
			request.Status = "completed"
			request.Conclusion = wanted
			request.CompletedAt = time.Now().UTC().Format(time.RFC3339)
		}
		run, err := github.CreateCheckRun(ctx, token, service.GetString("git_repo"), request)
		if err != nil {
			p.app.Logger().Warn("creating a GitHub check", "deployment", id, "error", err)
			return
		}
		p.saveGitHubCheckState(id, strconv.FormatInt(run.ID, 10), wanted)
		// The service may have been deleted while the run was being created: its delete
		// captured the runs it could see, which didn't include this one yet.
		if wanted == "in_progress" {
			if _, err := p.app.FindRecordById("deployments", id); errors.Is(err, sql.ErrNoRows) {
				if err := github.UpdateCheckRun(ctx, token, service.GetString("git_repo"), run.ID, githubServiceDeletedUpdate(service.GetString("name"))); err != nil {
					p.app.Logger().Warn("cancelling a GitHub check for a deleted deployment", "deployment", id, "error", err)
				}
			}
		}
		return
	}
	runID, err := strconv.ParseInt(idHex, 10, 64)
	if err != nil {
		return
	}
	update := github.CheckRunUpdate{Status: "in_progress", Output: output}
	if wanted != "in_progress" {
		update.Status = "completed"
		update.Conclusion = wanted
		update.CompletedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if err := github.UpdateCheckRun(ctx, token, service.GetString("git_repo"), runID, update); err != nil {
		var apiErr *github.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			p.saveGitHubCheckState(id, "", "")
			return
		}
		p.app.Logger().Warn("updating a GitHub check", "deployment", id, "error", err)
		return
	}
	p.saveGitHubCheckState(id, idHex, wanted)
}

func (p *Platform) saveGitHubCheckState(deploymentID, runID, state string) {
	_, err := p.app.DB().NewQuery("UPDATE deployments SET github_check_run_id = {:r}, github_check_state = {:s} WHERE id = {:id}").
		Bind(dbx.Params{"r": runID, "s": state, "id": deploymentID}).Execute()
	if err != nil {
		p.app.Logger().Warn("saving GitHub check state", "deployment", deploymentID, "error", err)
	}
}

func githubServiceIDs(service *core.Record) (installation, repository int64, err error) {
	installation, err = parseGitHubID(service.GetString("git_installation"))
	if err != nil {
		return 0, 0, err
	}
	repository, err = parseGitHubID(service.GetString("git_repo_id"))
	return installation, repository, err
}

func githubCheckOutput(service *core.Record, commit, state string) github.CheckOutput {
	name := service.GetString("name")
	shortCommit := commit
	if len(shortCommit) > 12 {
		shortCommit = shortCommit[:12]
	}
	out := github.CheckOutput{Title: "Deploying " + name, Summary: "Commit " + shortCommit + " on " + serviceRef(service) + ". Build logs are in the console."}
	switch state {
	case "success":
		out.Title = "Deployed " + name
	case "failure":
		out.Title = "Deploy failed"
		out.Summary = "The deploy failed. Build logs are in the console."
	case "cancelled":
		out.Title = "Superseded by a newer deploy"
	}
	return out
}

func githubCheckDetailsURL(app core.App, conf githubAppConfig, service *core.Record) string {
	u, err := url.Parse(conf.RedirectURL)
	if err != nil {
		return ""
	}
	namespace, err := app.FindRecordById("namespaces", service.GetString("namespace"))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%s://%s/app/ns/%s/services/%s", u.Scheme, u.Host, namespace.GetString("slug"), service.GetString("name"))
}

// handleGitHubRerequest starts a deploy when someone presses Re-run on a check.
func (p *Platform) handleGitHubRerequest(e *core.RequestEvent, delivery string, raw []byte) error {
	var event struct {
		Action   string `json:"action"`
		CheckRun struct {
			ID  int64 `json:"id"`
			App struct {
				ID int64 `json:"id"`
			} `json:"app"`
			ExternalID string `json:"external_id"`
			HeadSHA    string `json:"head_sha"`
		} `json:"check_run"`
		Repository struct {
			ID int64 `json:"id"`
		} `json:"repository"`
		Installation struct {
			ID int64 `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return e.BadRequestError("The check-run payload couldn't be read.", nil)
	}
	if event.Action != "rerequested" {
		return e.JSON(200, map[string]any{"ignored": "Action not handled."})
	}
	conf, err := githubApp(e.App)
	if err != nil || event.CheckRun.App.ID != conf.AppID {
		return e.JSON(200, map[string]any{"ignored": "Not this App's check."})
	}
	if !commitSHA.MatchString(event.CheckRun.HeadSHA) {
		return e.BadRequestError("The check has no commit.", nil)
	}
	deployment, err := e.App.FindRecordById("deployments", event.CheckRun.ExternalID)
	if err != nil {
		return e.JSON(200, map[string]any{"ignored": "The deployment is gone."})
	}
	service, err := e.App.FindRecordById("services", deployment.GetString("service"))
	if err != nil || service.GetString("git_provider") != "github" ||
		service.GetString("git_repo_id") != strconv.FormatInt(event.Repository.ID, 10) ||
		service.GetString("git_installation") != strconv.FormatInt(event.Installation.ID, 10) {
		return e.JSON(200, map[string]any{"ignored": "The service no longer builds from this repository."})
	}
	// Bind the event to the check run we recorded for this deployment, when we have one.
	if stored := deployment.GetString("github_check_run_id"); stored != "" && strconv.FormatInt(event.CheckRun.ID, 10) != stored {
		return e.JSON(200, map[string]any{"ignored": "Not the recorded check run for this deployment."})
	}
	if wait := p.githubLimits.take(strconv.FormatInt(event.Installation.ID, 10)); wait > 0 {
		p.recordGitHubRejected(e.App, delivery, "check_run", service.Id, strconv.FormatInt(event.Installation.ID, 10), strconv.FormatInt(event.Repository.ID, 10), serviceRef(service), event.CheckRun.HeadSHA, "Rate limited.")
		e.Response.Header().Set("Retry-After", strconv.Itoa(int(wait.Seconds()+0.999)))
		return e.TooManyRequestsError("Too many requests. Try again later.", nil)
	}
	row, err := e.App.FindFirstRecordByFilter("github_deliveries", "delivery_id = {:d} && service = {:s}", dbx.Params{"d": delivery, "s": service.Id})
	if err != nil {
		collection, err := e.App.FindCollectionByNameOrId("github_deliveries")
		if err != nil {
			return err
		}
		row = core.NewRecord(collection)
		row.Set("delivery_id", delivery)
		row.Set("service", service.Id)
		row.Set("event", "check_run")
		row.Set("installation", strconv.FormatInt(event.Installation.ID, 10))
		row.Set("repo_id", strconv.FormatInt(event.Repository.ID, 10))
		row.Set("branch", serviceRef(service))
		row.Set("commit", event.CheckRun.HeadSHA)
		row.Set("outcome", "pending")
		row.Set("message", "")
		if err := e.App.Save(row); err != nil {
			if isGitHubUniqueViolation(err) {
				return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
			}
			return err
		}
	} else if row.GetString("outcome") == "rejected" {
		row.Set("outcome", "pending")
		row.Set("message", "")
		if err := e.App.Save(row); err != nil {
			return err
		}
	} else {
		return e.JSON(200, map[string]any{"ignored": "Duplicate delivery."})
	}
	p.wakeGitHub()
	return e.JSON(202, map[string]any{"service": service.Id})
}
