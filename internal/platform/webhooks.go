package platform

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// A service can have webhooks that redeploy it when its branch is pushed. GitHub, GitLab and
// Gitea webhooks deploy exactly the pushed commit, never the branch's tip. A generic webhook,
// authorized by its secret alone, deploys the tip of the service's branch, like the Deploy
// button. See docs/webhooks.md.

const (
	webhookGitHub  = "github"
	webhookGitLab  = "gitlab"
	webhookGitea   = "gitea"
	webhookGeneric = "generic"

	// GitHub caps a payload at 25 MB, but a push's is far smaller, and only the head commit is read.
	maxWebhookBody = 5 << 20

	keepWebhookDeliveries   = 100
	webhookDeliveryLifetime = 30 * 24 * time.Hour
	listWebhookDeliveries   = 50
	maxWebhookName          = 64
)

var webhookKinds = []string{webhookGitHub, webhookGitLab, webhookGitea, webhookGeneric}

// A commit is a SHA-1 or, in a SHA-256 repository, a SHA-256, in lower-case hex.
var commitSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

func (p *Platform) bindWebhookRoutes(se *core.ServeEvent) {
	// The delivery handler validates webhook signatures and bearer secrets itself.
	r, svc := newRoutes(se), servicePath("id")
	r.POST("/api/webhooks/{id}", p.receiveWebhook, publicAccess()).
		Unbind(apis.DefaultRejectUnknownTokenMiddlewareId).
		Bind(apis.BodyLimit(maxWebhookBody))
	r.GET("/api/services/{id}/webhooks", p.listWebhooks, readAccess(svc))
	r.POST("/api/services/{id}/webhooks", requireApproved(p.createWebhook), writeAccess(svc).logs("webhook.created"))
	r.PATCH("/api/services/{id}/webhooks/{webhook}", requireApproved(p.updateWebhook), writeAccess(svc).logs("webhook.updated"))
	r.POST("/api/services/{id}/webhooks/{webhook}/rotate", requireApproved(p.rotateWebhook), writeAccess(svc).logs("webhook.rotated"))
	r.DELETE("/api/services/{id}/webhooks/{webhook}", requireApproved(p.deleteWebhook), deleteAccess(svc).logs("webhook.deleted"))
	r.GET("/api/services/{id}/webhooks/{webhook}/deliveries", p.listWebhookDeliveries, readAccess(svc))
}

func (p *Platform) bindWebhooks() {
	p.app.Cron().MustAdd("pruneWebhookDeliveries", "41 * * * *", func() {
		if err := pruneWebhookDeliveries(p.app, time.Now()); err != nil {
			p.app.Logger().Error("pruning webhook deliveries", "error", err)
		}
	})
}

// Console API

// webhookService is the service in the path, when the user holds role in its namespace.
func webhookService(e *core.RequestEvent, role string) (*core.Record, error) {
	svc, err := e.App.FindRecordById("services", e.Request.PathValue("id"))
	if err != nil {
		return nil, apis.NewNotFoundError("Service not found.", nil)
	}
	ns, err := e.App.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || e.Auth == nil || !canAccess(e.App, e.Auth, ns, role) {
		return nil, apis.NewNotFoundError("Service not found.", nil)
	}
	return svc, nil
}

// pathWebhook is the webhook in the path, when it belongs to svc.
func pathWebhook(e *core.RequestEvent, svc *core.Record) (*core.Record, error) {
	hook, err := e.App.FindRecordById("webhooks", e.Request.PathValue("webhook"))
	if err != nil || hook.GetString("service") != svc.Id {
		return nil, apis.NewNotFoundError("Webhook not found.", nil)
	}
	return hook, nil
}

// webhookURL is where a Git host sends deliveries: this API's own origin, as the caller reached it.
func webhookURL(e *core.RequestEvent, id string) string {
	scheme, host := publicOrigin(e.Request)
	return scheme + "://" + host + "/api/webhooks/" + id
}

// publicOrigin is the scheme and host a request was sent to, before any proxy: the hosted MCP
// server's loopback calls forward its caller's. It only shapes URLs shown back to the caller.
func publicOrigin(r *http.Request) (string, string) {
	scheme := "https"
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		scheme = strings.ToLower(strings.TrimSpace(strings.Split(proto, ",")[0]))
	} else if r.TLS == nil {
		scheme = "http"
	}
	host := r.Host
	if forwarded := strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Host"), ",")[0]); forwarded != "" {
		host = forwarded
	}
	return scheme, host
}

// webhookView is a webhook as the API shows it: never its secret.
func webhookView(e *core.RequestEvent, r *core.Record) map[string]any {
	return map[string]any{
		"id": r.Id, "name": r.GetString("name"), "kind": r.GetString("kind"), "url": webhookURL(e, r.Id), "path": "/api/webhooks/" + r.Id,
		"created_by": r.GetString("created_by"), "created": r.GetDateTime("created"), "updated": r.GetDateTime("updated"),
		"last_delivery_at": r.GetDateTime("last_delivery_at"),
	}
}

// gitBacked reports whether a service deploys from a Git repository, the only kind a webhook redeploys.
func gitBacked(app core.App, svc *core.Record) (bool, error) {
	if svc.GetString("source_filename") != "" {
		return false, nil
	}
	if rt, err := app.FindRecordById("runtimes", svc.GetString("runtime")); err == nil && rt.GetBool("application") {
		return false, nil
	}
	repoURL, err := sealedValue(app, svc, "repo_url")
	if err != nil {
		return false, err
	}
	return repoURL != "", nil
}

func (p *Platform) listWebhooks(e *core.RequestEvent) error {
	svc, err := webhookService(e, "readers")
	if err != nil {
		return err
	}
	hooks, err := e.App.FindRecordsByFilter("webhooks", "service = {:s}", "created", 0, 0, dbx.Params{"s": svc.Id})
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(hooks))
	for _, h := range hooks {
		out = append(out, webhookView(e, h))
	}
	return e.JSON(200, out)
}

type webhookBody struct {
	Kind *string `json:"kind"`
	Name *string `json:"name"`
}

// applyWebhookBody sets a webhook's kind and name from body. A field left out stays.
func applyWebhookBody(hook *core.Record, body webhookBody) error {
	if body.Kind != nil {
		if !slices.Contains(webhookKinds, *body.Kind) {
			return errors.New("Choose GitHub, GitLab, Gitea or generic.")
		}
		hook.Set("kind", *body.Kind)
	}
	if body.Name != nil {
		name := strings.TrimSpace(*body.Name)
		if len(name) > maxWebhookName || strings.IndexFunc(name, unicode.IsControl) >= 0 {
			return errors.New("A name can be up to 64 characters, without control characters.")
		}
		hook.Set("name", name)
	}
	return nil
}

// createWebhook adds a webhook to the service, returning its secret this once. A service can
// have several: one per repository host, or per mirror.
func (p *Platform) createWebhook(e *core.RequestEvent) error {
	svc, err := webhookService(e, "writers")
	if err != nil {
		return err
	}
	var body webhookBody
	if err := e.BindBody(&body); err != nil || body.Kind == nil {
		return e.BadRequestError("Choose GitHub, GitLab, Gitea or generic.", nil)
	}
	if ok, err := gitBacked(e.App, svc); err != nil {
		return err
	} else if !ok {
		return e.BadRequestError("Webhooks deploy services that build from a Git repository.", nil)
	}
	col, err := e.App.FindCollectionByNameOrId("webhooks")
	if err != nil {
		return err
	}
	hook := core.NewRecord(col)
	hook.Set("id", core.GenerateDefaultRandomId())
	hook.Set("service", svc.Id)
	hook.Set("namespace", svc.GetString("namespace"))
	user, key := principalRefs(e.Auth)
	hook.Set("created_by", user)
	hook.Set("created_by_key", key)
	if err := applyWebhookBody(hook, body); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	secret := randomHex(32)
	hook.Set("secret", secret)
	if err := e.App.Save(hook); err != nil {
		return err
	}
	out := webhookView(e, hook)
	out["secret"] = secret // the one time it's shown
	return e.JSON(200, out)
}

// updateWebhook changes a webhook's kind or name. Its secret stays.
func (p *Platform) updateWebhook(e *core.RequestEvent) error {
	svc, err := webhookService(e, "writers")
	if err != nil {
		return err
	}
	hook, err := pathWebhook(e, svc)
	if err != nil {
		return err
	}
	var body webhookBody
	if err := e.BindBody(&body); err != nil {
		return e.BadRequestError("Invalid body.", nil)
	}
	if err := applyWebhookBody(hook, body); err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if err := e.App.Save(hook); err != nil {
		return err
	}
	return e.JSON(200, webhookView(e, hook))
}

// rotateWebhook replaces the secret. The old one stops working at once: a Git host holds one secret.
func (p *Platform) rotateWebhook(e *core.RequestEvent) error {
	svc, err := webhookService(e, "writers")
	if err != nil {
		return err
	}
	hook, err := pathWebhook(e, svc)
	if err != nil {
		return err
	}
	secret := randomHex(32)
	hook.Set("secret", secret)
	if err := e.App.Save(hook); err != nil {
		return err
	}
	out := webhookView(e, hook)
	out["secret"] = secret
	return e.JSON(200, out)
}

func (p *Platform) deleteWebhook(e *core.RequestEvent) error {
	svc, err := webhookService(e, "writers")
	if err != nil {
		return err
	}
	hook, err := pathWebhook(e, svc)
	if err != nil {
		return err
	}
	if err := e.App.Delete(hook); err != nil {
		return err
	}
	p.webhookLimits.forget(hook.Id)
	return e.NoContent(204)
}

func (p *Platform) listWebhookDeliveries(e *core.RequestEvent) error {
	svc, err := webhookService(e, "readers")
	if err != nil {
		return err
	}
	hook, err := pathWebhook(e, svc)
	if err != nil {
		return err
	}
	rows, err := e.App.FindRecordsByFilter("webhook_deliveries", "webhook = {:w}", "-created", listWebhookDeliveries, 0, dbx.Params{"w": hook.Id})
	if err != nil {
		return err
	}
	out := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		out = append(out, map[string]any{
			"id": r.Id, "delivery_id": r.GetString("delivery_id"), "event": r.GetString("event"),
			"branch": r.GetString("branch"), "commit": r.GetString("commit"), "outcome": r.GetString("outcome"),
			"message": r.GetString("message"), "deployment": r.GetString("deployment"),
			"created": r.GetDateTime("created"), "updated": r.GetDateTime("updated"),
		})
	}
	return e.JSON(200, out)
}

// Deliveries

// webhookPush is what a delivery asks for, once it's authenticated and read.
type webhookPush struct {
	event, deliveryID, branch, commit string
	// Why the delivery deploys nothing, when it doesn't.
	ignored string
	ping    bool
	// The service's branch was deleted upstream, or pushed to and so exists.
	branchDeleted, branchPushed bool
}

// pushPayload holds the fields of a GitHub, GitLab or Gitea push that a deploy needs.
type pushPayload struct {
	Ref         string  `json:"ref"`
	After       string  `json:"after"`
	Deleted     bool    `json:"deleted"`
	CheckoutSHA *string `json:"checkout_sha"`
	ObjectKind  string  `json:"object_kind"`
}

var errWebhookPayload = errors.New("The payload isn't a push event this webhook can read.")

func (p *Platform) receiveWebhook(e *core.RequestEvent) error {
	// Failures are limited per webhook and caller. Keyed on the IP alone, callers behind one
	// proxy, or GitHub's shared delivery addresses, would throttle every tenant's webhooks.
	ip := e.Request.PathValue("id") + "|" + e.RealIP()
	if wait := p.webhookFailures.wait(ip); wait > 0 {
		return tooManyWebhooks(e, wait)
	}
	hook, err := e.App.FindRecordById("webhooks", e.Request.PathValue("id"))
	if err != nil {
		p.webhookFailures.take(ip)
		return e.NotFoundError("Webhook not found.", nil)
	}
	// The exact bytes the sender signed: read before anything parses the body.
	raw, err := io.ReadAll(e.Request.Body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return e.Error(http.StatusRequestEntityTooLarge, "The payload is too large.", nil)
		}
		return e.BadRequestError("The payload couldn't be read.", nil)
	}
	secret, err := sealedValue(e.App, hook, "secret")
	if err != nil {
		return err
	}
	if secret == "" || !webhookAuthorized(hook.GetString("kind"), e.Request.Header, raw, secret) {
		p.webhookFailures.take(ip)
		return e.UnauthorizedError("Unauthorized.", nil)
	}
	if wait := p.webhookLimits.take(hook.Id); wait > 0 {
		return tooManyWebhooks(e, wait)
	}

	svc, err := e.App.FindRecordById("services", hook.GetString("service"))
	if err != nil {
		return e.NotFoundError("Webhook not found.", nil)
	}
	if err := prepareGitHubCloneToken(e.Request.Context(), e.App, svc); err != nil {
		return githubCredentialError(err)
	}
	push, err := readWebhookPush(hook.GetString("kind"), e.Request.Header, raw, svc.GetString("ref"))
	if err != nil {
		return e.BadRequestError(err.Error(), nil)
	}
	if push.ping {
		return e.JSON(200, map[string]any{"ok": true})
	}
	status, body, err := deliverWebhook(e.App, hook, svc, push)
	if err != nil {
		return err
	}
	return e.JSON(status, body)
}

func tooManyWebhooks(e *core.RequestEvent, wait time.Duration) error {
	e.Response.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
	return e.TooManyRequestsError("Too many requests. Try again later.", nil)
}

// webhookCreatorProblem says why the webhook's creator can't deploy any more: their account
// was disabled, or they lost write access to the namespace. Scheduled jobs check the same.
func webhookCreatorProblem(app core.App, hook, svc *core.Record) string {
	if keyID := hook.GetString("created_by_key"); keyID != "" {
		key, err := app.FindRecordById(apiKeysCollection, keyID)
		if err != nil || !principalActive(app, key) || !canAccessID(app, key, svc.GetString("namespace"), "writers") {
			return "The API key that created this webhook was revoked or can no longer deploy. Create the webhook again."
		}
		return ""
	}
	creator := hook.GetString("created_by")
	if creator != "" {
		if _, err := app.FindRecordById(core.CollectionNameSuperusers, creator); err == nil {
			return ""
		}
	}
	user, err := app.FindRecordById("users", creator)
	if err != nil || !user.GetBool("approved") {
		return "The account that created this webhook is unavailable or disabled. Create the webhook again with an approved account."
	}
	ns, err := app.FindRecordById("namespaces", svc.GetString("namespace"))
	if err != nil || !hasNamespaceAccess(app, ns, user.Id, "writers") {
		return "The account that created this webhook no longer has write access. Create the webhook again as a namespace writer."
	}
	return ""
}

// webhookAuthorized checks a delivery's signature or token against the webhook's secret, in
// constant time.
func webhookAuthorized(kind string, h http.Header, raw []byte, secret string) bool {
	switch kind {
	case webhookGitHub, webhookGitea:
		// Gitea's forks don't all send X-Gitea-Signature, but they do send this.
		given, ok := strings.CutPrefix(h.Get("X-Hub-Signature-256"), "sha256=")
		if !ok {
			return false
		}
		sig, err := hex.DecodeString(given)
		if err != nil {
			return false
		}
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(raw)
		return hmac.Equal(mac.Sum(nil), sig)
	case webhookGitLab:
		return equalSecret(h.Get("X-Gitlab-Token"), secret)
	case webhookGeneric:
		given, ok := strings.CutPrefix(h.Get("Authorization"), "Bearer ")
		return ok && equalSecret(given, secret)
	}
	return false
}

// equalSecret compares hashes, so the time taken says nothing about the secret's length either.
func equalSecret(given, secret string) bool {
	a, b := sha256.Sum256([]byte(given)), sha256.Sum256([]byte(secret))
	return given != "" && subtle.ConstantTimeCompare(a[:], b[:]) == 1
}

func firstHeader(h http.Header, names ...string) string {
	for _, n := range names {
		if v := h.Get(n); v != "" {
			return v
		}
	}
	return ""
}

// cleanHeader keeps a header value short and printable, for storing.
func cleanHeader(v string, n int) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.TrimSpace(v))
	if len(v) > n {
		v = v[:n]
	}
	return v
}

// readWebhookPush reads an authenticated delivery: its event, and for a push to the service's
// branch, the commit to deploy. A generic webhook reads nothing: it deploys the branch.
func readWebhookPush(kind string, h http.Header, raw []byte, serviceRef string) (webhookPush, error) {
	var push webhookPush
	switch kind {
	case webhookGeneric:
		push.event = "deploy"
		push.branch = serviceRef
		return push, nil
	case webhookGitHub:
		push.event = h.Get("X-GitHub-Event")
		push.deliveryID = h.Get("X-GitHub-Delivery")
	case webhookGitLab:
		push.event = h.Get("X-Gitlab-Event")
		push.deliveryID = h.Get("X-Gitlab-Event-UUID")
	case webhookGitea:
		push.event = firstHeader(h, "X-Gitea-Event", "X-Forgejo-Event", "X-Gogs-Event")
		push.deliveryID = firstHeader(h, "X-Gitea-Delivery", "X-Forgejo-Delivery", "X-Gogs-Delivery", "X-GitHub-Delivery")
	}
	push.event = cleanHeader(push.event, 64)
	push.deliveryID = cleanHeader(push.deliveryID, 128)
	if kind == webhookGitHub && push.event == "ping" {
		push.ping = true
		return push, nil
	}

	var payload pushPayload
	body := raw
	if ct, _, _ := mime.ParseMediaType(h.Get("Content-Type")); ct == "application/x-www-form-urlencoded" {
		form, err := url.ParseQuery(string(raw))
		if err != nil || form.Get("payload") == "" {
			return push, errWebhookPayload
		}
		body = []byte(form.Get("payload"))
	}
	isPush := push.event == "push" || push.event == ""
	if kind == webhookGitLab {
		isPush = push.event == "Push Hook" || push.event == "System Hook" || push.event == ""
	}
	if !isPush {
		push.ignored = "Not a push event."
		return push, nil
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return push, errWebhookPayload
	}
	if kind == webhookGitLab && payload.ObjectKind != "" && payload.ObjectKind != "push" {
		push.ignored = "Not a push event."
		return push, nil
	}
	if payload.Ref == "" || payload.After == "" {
		if push.event == "" {
			push.ignored = "Not a push event."
			return push, nil
		}
		return push, errWebhookPayload
	}
	branch, ok := strings.CutPrefix(payload.Ref, "refs/heads/")
	if !ok {
		push.ignored = "Not a branch push."
		return push, nil
	}
	push.branch = cleanHeader(branch, 255)
	if branch != serviceRef && payload.Ref != serviceRef {
		push.ignored = "Not the service's branch."
		return push, nil
	}
	commit := payload.After
	if kind == webhookGitLab && payload.CheckoutSHA != nil && *payload.CheckoutSHA != "" {
		commit = *payload.CheckoutSHA
	}
	if payload.Deleted || strings.Trim(commit, "0") == "" {
		push.ignored = "The branch was deleted."
		push.branchDeleted = true
		return push, nil
	}
	push.branchPushed = true
	if !commitSHA.MatchString(commit) {
		return push, errors.New("The pushed commit isn't a full commit hash.")
	}
	push.commit = commit
	return push, nil
}

// deliverWebhook records a delivery and deploys what it asks for, unless it's a duplicate or
// a replay. It returns the response status and body.
func deliverWebhook(app core.App, hook, svc *core.Record, push webhookPush) (int, map[string]any, error) {
	status, body := 0, map[string]any{}
	err := app.RunInTransaction(func(tx core.App) error {
		hook, err := tx.FindRecordById("webhooks", hook.Id)
		if err != nil {
			return err
		}
		svc, err := tx.FindRecordById("services", svc.Id)
		if err != nil {
			return err
		}
		var delivery *core.Record
		if push.deliveryID != "" {
			delivery, _ = tx.FindFirstRecordByFilter("webhook_deliveries", "webhook = {:w} && delivery_id = {:d}",
				dbx.Params{"w": hook.Id, "d": push.deliveryID})
		}
		// A delivery seen before runs again only as a redelivery of the latest one, after it
		// didn't deploy. An older one replayed would roll the service back.
		if delivery != nil && (hook.GetString("last_delivery_id") != push.deliveryID || !retryableDelivery(tx, delivery)) {
			status, body = 200, map[string]any{"ignored": "Duplicate delivery."}
			return nil
		}
		if delivery == nil {
			col, err := tx.FindCollectionByNameOrId("webhook_deliveries")
			if err != nil {
				return err
			}
			delivery = core.NewRecord(col)
			delivery.Set("webhook", hook.Id)
			delivery.Set("delivery_id", push.deliveryID)
		}
		delivery.Set("event", push.event)
		delivery.Set("branch", push.branch)
		delivery.Set("commit", push.commit)
		delivery.Set("deployment", "")
		// The service shows when its Git branch is gone. The flag is display only, and the next
		// fetch corrects it either way.
		if push.branchDeleted || push.branchPushed {
			if err := setRefMissing(tx, svc, push.branchDeleted, types.NowDateTime()); err != nil {
				return err
			}
		}

		outcome, message := "", ""
		switch {
		case push.ignored != "":
			outcome, message = "ignored", push.ignored
			status, body = 200, map[string]any{"ignored": message}
		case push.commit != "" && commitDeployed(tx, svc, push.commit):
			outcome, message = "ignored", "This commit is already deployed."
			status, body = 200, map[string]any{"ignored": message}
		default:
			outcome, message, status, body, err = webhookDeploy(tx, hook, svc, push)
			if err != nil {
				return err
			}
			if id, ok := body["deployment"].(string); ok {
				delivery.Set("deployment", id)
			}
		}
		if outcome == "deployed" {
			if err := writeActivity(tx, activityEvent{Namespace: svc.GetString("namespace"), RequestID: randomHex(16), Source: "webhook", OperationKey: fmt.Sprint(body["deployment"]), Action: "deployment.requested", ActorKind: "webhook", ActorID: hook.Id, ActorLabel: activityLabel(hook), ResourceType: "service", ResourceID: svc.Id, ResourceName: activityLabel(svc), Result: "accepted", HTTPStatus: 202, Method: "POST", Route: "/api/webhooks/{id}", Details: map[string]any{"deployment_id": body["deployment"], "commit": push.commit, "branch": activityText(push.branch)}}); err != nil {
				return err
			}
		}
		delivery.Set("outcome", outcome)
		delivery.Set("message", message)
		if err := tx.Save(delivery); err != nil {
			return err
		}
		hook.Set("last_delivery_at", types.NowDateTime())
		hook.Set("last_delivery_id", push.deliveryID)
		return tx.Save(hook)
	})
	if err != nil {
		return 0, nil, err
	}
	return status, body, nil
}

// webhookDeploy starts the deploy a delivery asks for. A deploy the service can't start now is
// a rejected delivery, not an error.
func webhookDeploy(tx core.App, hook, svc *core.Record, push webhookPush) (outcome, message string, status int, body map[string]any, err error) {
	if message := webhookCreatorProblem(tx, hook, svc); message != "" {
		return "rejected", message, http.StatusForbidden, map[string]any{"message": message}, nil
	}
	if ok, err := gitBacked(tx, svc); err != nil {
		return "", "", 0, nil, err
	} else if !ok {
		message = "The service doesn't build from a Git repository."
		return "rejected", message, http.StatusUnprocessableEntity, map[string]any{"message": message}, nil
	}
	opts := deployOptions{Webhook: hook.Id}
	if push.commit != "" {
		opts.Ref, opts.Pinned = push.commit, true
		opts.Message = "Deploying " + short(push.commit) + " from a push to " + push.branch
	} else {
		opts.Message = "Deploying the latest commit on " + svc.GetString("ref") + " from a webhook"
	}
	dep, err := startDeploy(tx, svc, opts)
	var unmet *unmetEnvError
	switch {
	case errors.As(err, &unmet):
		return "rejected", unmet.msg, http.StatusUnprocessableEntity, map[string]any{"message": unmet.msg}, nil
	case errors.Is(err, errNoRuntime):
		message = "The service's runtime isn't ready yet. Try again later."
		return "rejected", message, http.StatusServiceUnavailable, map[string]any{"message": message}, nil
	case errors.Is(err, errNoRunnerInPool):
		message = "No capacity is available for this service right now. Try again later."
		return "rejected", message, http.StatusServiceUnavailable, map[string]any{"message": message}, nil
	case err != nil:
		return "", "", 0, nil, err
	}
	body = map[string]any{"deployment": dep.Id}
	message = "Deploying the latest commit on " + svc.GetString("ref") + "."
	if push.commit != "" {
		body["commit"] = push.commit
		message = "Deploying " + short(push.commit) + "."
	}
	return "deployed", message, http.StatusAccepted, body, nil
}

// retryableDelivery reports whether a delivery didn't deploy for a reason a redelivery can fix:
// the service couldn't deploy then, or its deploy failed.
func retryableDelivery(app core.App, delivery *core.Record) bool {
	switch delivery.GetString("outcome") {
	case "rejected":
		return true
	case "deployed":
		dep, err := app.FindRecordById("deployments", delivery.GetString("deployment"))
		return err != nil || dep.GetString("status") == "failed"
	}
	return false
}

// commitDeployed reports whether the service runs this commit, or a deploy of it is under way.
func commitDeployed(app core.App, svc *core.Record, commit string) bool {
	if rel, err := app.FindRecordById("releases", svc.GetString("release")); err == nil &&
		(rel.GetString("commit_sha") == commit || pinnedCommit(rel) == commit) {
		return true
	}
	deps, err := app.FindRecordsByFilter("deployments",
		"service = {:s} && (status = 'checking_out' || status = 'building' || status = 'rolling_out')", "", 0, 0, dbx.Params{"s": svc.Id})
	if err != nil {
		return false
	}
	for _, dep := range deps {
		if rel, err := app.FindRecordById("releases", dep.GetString("release")); err == nil &&
			(rel.GetString("commit_sha") == commit || pinnedCommit(rel) == commit) {
			return true
		}
	}
	return false
}

// pinnedCommit is the exact commit a release checks out, or "" when it follows a branch or tag.
func pinnedCommit(rel *core.Record) string {
	if rel.GetBool("pinned") {
		return rel.GetString("ref")
	}
	return ""
}

// pruneWebhookDeliveries keeps each webhook's latest deliveries, and none older than the lifetime.
func pruneWebhookDeliveries(app core.App, now time.Time) error {
	cutoff, err := types.ParseDateTime(now.Add(-webhookDeliveryLifetime).UTC())
	if err != nil {
		return err
	}
	if _, err := app.DB().Delete("webhook_deliveries", dbx.NewExp("created < {:c}", dbx.Params{"c": cutoff.String()})).Execute(); err != nil {
		return err
	}
	_, err = app.DB().NewQuery(fmt.Sprintf(`DELETE FROM webhook_deliveries WHERE id IN (
		SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY webhook ORDER BY created DESC, id DESC) AS n FROM webhook_deliveries)
		WHERE n > %d)`, keepWebhookDeliveries)).Execute()
	return err
}

// Rate limiting

// tokenBuckets limits events per key: each key holds up to burst tokens, refilled one every
// interval. They're process-local, and reset on restart.
type tokenBuckets struct {
	burst    float64
	interval time.Duration
	now      func() time.Time

	mu      sync.Mutex
	buckets map[string]*tokenBucket
}

type tokenBucket struct {
	tokens float64
	at     time.Time
}

func newTokenBuckets(burst int, interval time.Duration) *tokenBuckets {
	return &tokenBuckets{burst: float64(burst), interval: interval, now: time.Now, buckets: map[string]*tokenBucket{}}
}

// refill brings a key's bucket up to date. Callers hold mu.
func (b *tokenBuckets) refill(key string) *tokenBucket {
	now := b.now()
	t, ok := b.buckets[key]
	if !ok {
		// Forget full buckets now and then, so the map stays the size of current traffic.
		if len(b.buckets) >= 10000 {
			for k, o := range b.buckets {
				if o.tokens+float64(now.Sub(o.at))/float64(b.interval) >= b.burst {
					delete(b.buckets, k)
				}
			}
		}
		t = &tokenBucket{tokens: b.burst, at: now}
		b.buckets[key] = t
		return t
	}
	t.tokens = min(b.burst, t.tokens+float64(now.Sub(t.at))/float64(b.interval))
	t.at = now
	return t
}

func (b *tokenBuckets) waitFor(t *tokenBucket) time.Duration {
	if t.tokens >= 1 {
		return 0
	}
	return time.Duration((1 - t.tokens) * float64(b.interval))
}

// take spends a token, or says how long until one is there.
func (b *tokenBuckets) take(key string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.refill(key)
	if wait := b.waitFor(t); wait > 0 {
		return wait
	}
	t.tokens--
	return 0
}

// wait says how long until a key has a token, without spending one.
func (b *tokenBuckets) wait(key string) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.waitFor(b.refill(key))
}

func (b *tokenBuckets) forget(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.buckets, key)
}
