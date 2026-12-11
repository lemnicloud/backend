package platform

import (
	"context"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const (
	githubCommitA = "0123456789abcdef0123456789abcdef01234567"
	githubCommitB = "89abcdef0123456789abcdef0123456789abcdef"
)

func setResolvedRef(t *testing.T, f scheduleFixture, svc *core.Record, resolved string) {
	t.Helper()
	if err := saveGitHubResolvedRef(f.app, svc, resolved); err != nil {
		t.Fatal(err)
	}
}

func serviceDeployments(t *testing.T, f scheduleFixture, svc *core.Record) int {
	t.Helper()
	n, err := f.app.CountRecords("deployments", dbx.HashExp{"service": svc.Id})
	if err != nil {
		t.Fatal(err)
	}
	return int(n)
}

// A tag named like the branch a service follows must not deploy it: someone who can push tags
// could otherwise ship an unreviewed commit past branch protection.
func TestGitHubSameNameTagPushDoesNotDeployBranchService(t *testing.T) {
	f, svc := githubWebhookSetupRefs(t, "main", []string{"main"}, []string{"main"})
	setResolvedRef(t, f, svc, "refs/heads/main")

	postGitHubWebhook(t, f, "push", "tag-main", pushBody("refs/tags/main", githubCommitA), githubWebhookSecret, 200, "No service deploys")
	if row := deliveryByID(t, f, "tag-main"); row.GetString("service") != "" || row.GetString("outcome") != "ignored" || row.GetString("ref_kind") != "tag" {
		t.Fatalf("tag delivery = %+v", row.PublicExport())
	}
	f.p.processGitHubDeliveries(context.Background())
	if n := serviceDeployments(t, f, svc); n != 0 {
		t.Fatalf("a same-name tag push started %d deployments", n)
	}

	postGitHubWebhook(t, f, "push", "branch-main", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	if row := deliveryByID(t, f, "branch-main"); row.GetString("outcome") != "deployed" {
		t.Fatalf("branch push outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
}

// A service saved before ref kinds were recorded is resolved on GitHub before anything
// deploys; when a branch and a tag share the name, the branch wins as it does on save.
func TestGitHubUnresolvedServiceResolvedBeforeTagPushDeploys(t *testing.T) {
	f, svc := githubWebhookSetupRefs(t, "main", []string{"main"}, []string{"main"})
	// Unresolved, the handler matches by name for either kind and leaves the rest to the job.
	if !githubPushMatches(svc, "main", "tag") || !githubPushMatches(svc, "main", "branch") || githubPushMatches(svc, "other", "branch") {
		t.Fatal("an unresolved service doesn't match by name")
	}
	// The row the handler writes for a tag push. Posting it would start the token warmer,
	// which resolves the service concurrently; the outcome is the same either way.
	mustCreate(t, f.app, "github_deliveries", map[string]any{
		"delivery_id": "legacy-tag", "event": "push", "installation": "99", "repo_id": "456",
		"branch": "main", "ref_kind": "tag", "commit": githubCommitA, "service": svc.Id, "outcome": "pending",
	})
	f.p.processGitHubDeliveries(context.Background())
	row := deliveryByID(t, f, "legacy-tag")
	if row.GetString("outcome") != "ignored" || row.GetString("deployment") != "" {
		t.Fatalf("legacy tag delivery = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
	if n := serviceDeployments(t, f, svc); n != 0 {
		t.Fatalf("a same-name tag push started %d deployments", n)
	}
	svc, _ = f.app.FindRecordById("services", svc.Id)
	if svc.GetString("git_resolved_ref") != "refs/heads/main" {
		t.Fatalf("resolved ref = %q", svc.GetString("git_resolved_ref"))
	}
	// Resolved now, so the next tag push isn't matched at all.
	postGitHubWebhook(t, f, "push", "legacy-tag-2", pushBody("refs/tags/main", githubCommitB), githubWebhookSecret, 200, "No service deploys")
}

func TestGitHubSameNameBranchPushDoesNotDeployTagService(t *testing.T) {
	f, svc := githubWebhookSetupRefs(t, "v1", []string{"v1"}, []string{"v1"})
	// The tag existed alone when the source was saved.
	setResolvedRef(t, f, svc, "refs/tags/v1")

	postGitHubWebhook(t, f, "push", "branch-v1", pushBody("refs/heads/v1", githubCommitA), githubWebhookSecret, 200, "No service deploys")
	f.p.processGitHubDeliveries(context.Background())
	if n := serviceDeployments(t, f, svc); n != 0 {
		t.Fatalf("a same-name branch push started %d deployments", n)
	}

	postGitHubWebhook(t, f, "push", "tag-v1", pushBody("refs/tags/v1", githubCommitB), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	if row := deliveryByID(t, f, "tag-v1"); row.GetString("outcome") != "deployed" {
		t.Fatalf("tag push outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
}

// An unresolved tag service still deploys its tag pushes: the job resolves it first.
func TestGitHubUnresolvedTagServiceDeploysTagPush(t *testing.T) {
	f, svc := githubWebhookSetup(t, "v1.0.0")
	postGitHubWebhook(t, f, "push", "tag-legacy", pushBody("refs/tags/v1.0.0", githubCommitA), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	if row := deliveryByID(t, f, "tag-legacy"); row.GetString("outcome") != "deployed" {
		t.Fatalf("tag push outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
	svc, _ = f.app.FindRecordById("services", svc.Id)
	if svc.GetString("git_resolved_ref") != "refs/tags/v1.0.0" {
		t.Fatalf("resolved ref = %q", svc.GetString("git_resolved_ref"))
	}
	// A branch push of the same name doesn't match the resolved tag service.
	postGitHubWebhook(t, f, "push", "branch-legacy", pushBody("refs/heads/v1.0.0", githubCommitB), githubWebhookSecret, 200, "No service deploys")
}

// An empty ref follows the default branch: only a branch push of that branch deploys it.
func TestGitHubDefaultBranchServiceMatchesOnlyDefaultBranchPushes(t *testing.T) {
	f, svc := githubWebhookSetupRefs(t, "", []string{"main", "develop"}, []string{"main"})

	postGitHubWebhook(t, f, "push", "default-tag", pushBody("refs/tags/main", githubCommitA), githubWebhookSecret, 200, "No service deploys")
	postGitHubWebhook(t, f, "push", "default-other", pushBody("refs/heads/develop", githubCommitA), githubWebhookSecret, 200, "No service deploys")
	postGitHubWebhook(t, f, "push", "default-branch", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 202, "services")
	f.p.processGitHubDeliveries(context.Background())
	if row := deliveryByID(t, f, "default-branch"); row.GetString("outcome") != "deployed" {
		t.Fatalf("default branch push outcome = %q (%s)", row.GetString("outcome"), row.GetString("message"))
	}
	if n := serviceDeployments(t, f, svc); n != 1 {
		t.Fatalf("deployments = %d, want 1", n)
	}
}

// Pushes no service deploys, such as a Dependabot burst, don't use up the installation's limit.
func TestGitHubPushRateLimitCountsOnlyMatchedPushes(t *testing.T) {
	f, svc := githubWebhookSetup(t, "main")
	setResolvedRef(t, f, svc, "refs/heads/main")
	f.p.githubLimits = newTokenBuckets(1, time.Hour)

	for _, delivery := range []string{"bot-1", "bot-2", "bot-3", "bot-4"} {
		postGitHubWebhook(t, f, "push", delivery, pushBody("refs/heads/dependabot/npm/left-pad", githubCommitA), githubWebhookSecret, 200, "No service deploys")
	}
	postGitHubWebhook(t, f, "push", "real-1", pushBody("refs/heads/main", githubCommitA), githubWebhookSecret, 202, "services")

	// Over the limit: recorded once as rejected without a service, so a redelivery can retry.
	postGitHubWebhook(t, f, "push", "real-2", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 429, "Too many requests")
	postGitHubWebhook(t, f, "push", "real-2", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 429, "Too many requests")
	row := deliveryByID(t, f, "real-2")
	if row.GetString("service") != "" || row.GetString("outcome") != "rejected" || row.GetString("message") != "Rate limited." {
		t.Fatalf("limited delivery = %+v", row.PublicExport())
	}
	// A limited push to an unfollowed branch still isn't limited.
	postGitHubWebhook(t, f, "push", "bot-5", pushBody("refs/heads/dependabot/npm/left-pad", githubCommitB), githubWebhookSecret, 200, "No service deploys")

	f.p.githubLimits = newTokenBuckets(30, 2*time.Second)
	postGitHubWebhook(t, f, "push", "real-2", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 202, "services")
	row = deliveryByID(t, f, "real-2")
	if row.GetString("service") != svc.Id || row.GetString("outcome") != "pending" {
		t.Fatalf("redelivered row = %+v", row.PublicExport())
	}
	postGitHubWebhook(t, f, "push", "real-2", pushBody("refs/heads/main", githubCommitB), githubWebhookSecret, 200, "Duplicate delivery")
}
