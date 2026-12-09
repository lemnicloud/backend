package platform

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"angelcloud/backend/internal/github"
	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
	"github.com/golang-jwt/jwt/v5"
)

// GitHub App settings live in one global platform_config key. The private key and secrets
// never reach a runner or an edge; see runnerConfigKey and the edge allowlist.
const githubAppKey = "github.app"

type githubAppConfig struct {
	AppID         int64  `json:"app_id"`
	Slug          string `json:"slug"`
	ClientID      string `json:"client_id"`
	ClientSecret  string `json:"client_secret"`
	PrivateKey    string `json:"private_key"`
	WebhookSecret string `json:"webhook_secret"`
	RedirectURL   string `json:"redirect_url"`
}

var githubAppSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)

// parseGitHubApp reads and checks a github.app value. The error is shown to the operator.
func parseGitHubApp(raw string) (githubAppConfig, error) {
	var c githubAppConfig
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return c, errors.New("Provide the GitHub App settings as JSON.")
	}
	u, err := url.Parse(c.RedirectURL)
	switch {
	case c.AppID <= 0:
		return c, errors.New("The GitHub App ID is missing.")
	case !githubAppSlug.MatchString(c.Slug):
		return c, errors.New("The GitHub App slug is missing or invalid.")
	case strings.TrimSpace(c.ClientID) == "":
		return c, errors.New("The GitHub App client ID is missing.")
	case strings.TrimSpace(c.ClientSecret) == "":
		return c, errors.New("The GitHub App client secret is missing.")
	case strings.TrimSpace(c.PrivateKey) == "":
		return c, errors.New("The GitHub App private key is missing.")
	case strings.TrimSpace(c.WebhookSecret) == "":
		return c, errors.New("The GitHub App webhook secret is missing.")
	case len(c.WebhookSecret) < 16:
		return c, errors.New("The GitHub App webhook secret must be at least 16 characters.")
	case err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return c, errors.New("The GitHub App redirect URL must be an HTTPS URL without credentials, query, or fragment.")
	}
	if _, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(c.PrivateKey)); err != nil {
		return c, errors.New("The GitHub App private key isn't a PEM-encoded RSA key.")
	}
	return c, nil
}

func githubApp(app core.App) (githubAppConfig, error) {
	return parseGitHubApp(configRaw(app, githubAppKey))
}

type githubAuthorization struct {
	user, namespace, verifier string
	expires                   time.Time
}

type githubAuthorizations struct {
	sync.Mutex
	states map[string]githubAuthorization
}

var (
	githubRefreshMu    sync.Mutex
	errGitHubReconnect = errors.New("github: reconnect required")
)

func (p *Platform) bindGitHub(se *core.ServeEvent) {
	r := newRoutes(se)
	r.GET("/api/namespaces/{id}/github/connections", p.listGitHubConnections, readAccess(namespacePath("id")))
	r.POST("/api/namespaces/{id}/github/connections", requireApproved(p.startGitHubConnection), userOnly()).Bind(apis.BodyLimit(4096))
	r.POST("/api/github/connections/complete", requireApproved(p.completeGitHubConnection), userOnly()).Bind(apis.BodyLimit(16384))
	r.DELETE("/api/namespaces/{id}/github/connections/{connection}", requireApproved(p.deleteGitHubConnection), deleteAccess(namespacePath("id")))
	r.GET("/api/namespaces/{id}/github/repositories", p.listGitHubRepositories, userOnly())
	r.GET("/api/namespaces/{id}/github/repositories/{repoId}/refs", p.listGitHubRefs, userOnly())
	r.POST("/api/github/webhook", p.receiveGitHubWebhook, publicAccess()).
		Unbind(apis.DefaultRejectUnknownTokenMiddlewareId).
		Bind(apis.BodyLimit(5 << 20))
	p.app.Cron().MustAdd("pruneGitHubDeliveries", "37 * * * *", func() {
		if err := pruneGitHubDeliveries(p.app, time.Now()); err != nil {
			p.app.Logger().Error("pruning GitHub deliveries", "error", err)
		}
	})
}

func githubPKCE(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func githubAuthorizeURL(conf githubAppConfig, state, challenge string) string {
	q := url.Values{}
	q.Set("client_id", conf.ClientID)
	q.Set("redirect_uri", conf.RedirectURL)
	q.Set("state", state)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("allow_signup", "false")
	return github.WebBase + "/login/oauth/authorize?" + q.Encode()
}

func (p *Platform) startGitHubConnection(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	conf, err := githubApp(e.App)
	if err != nil {
		return apis.NewApiError(503, "GitHub isn't configured by the operator.", nil)
	}
	user := principalUserID(e.Auth)
	if user == "" {
		return e.UnauthorizedError("Sign in to connect GitHub.", nil)
	}
	state, verifier := randomHex(32), randomHex(32)
	h := &p.githubAuth
	h.Lock()
	defer h.Unlock()
	if h.states == nil {
		h.states = map[string]githubAuthorization{}
	}
	now := time.Now()
	for key, pending := range h.states {
		if now.After(pending.expires) {
			delete(h.states, key)
		}
	}
	count := 0
	for _, pending := range h.states {
		if pending.user == user {
			count++
		}
	}
	if count >= 10 {
		return apis.NewApiError(429, "Finish a pending GitHub connection or try again later.", nil)
	}
	if len(h.states) >= 1000 {
		return apis.NewApiError(429, "Too many pending GitHub connections. Try again later.", nil)
	}
	h.states[state] = githubAuthorization{user: user, namespace: ns.Id, verifier: verifier, expires: now.Add(10 * time.Minute)}
	return e.JSON(200, map[string]string{"url": githubAuthorizeURL(conf, state, githubPKCE(verifier))})
}

func (p *Platform) completeGitHubConnection(e *core.RequestEvent) (result error) {
	var body struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if e.BindBody(&body) != nil || body.Code == "" || body.State == "" {
		return e.BadRequestError("GitHub authorization was not completed.", nil)
	}
	user := principalUserID(e.Auth)
	if user == "" {
		return e.UnauthorizedError("Sign in to connect GitHub.", nil)
	}
	h := &p.githubAuth
	h.Lock()
	pending, ok := h.states[body.State]
	if ok && pending.user == user {
		delete(h.states, body.State)
	}
	h.Unlock()
	if !ok || pending.user != user || time.Now().After(pending.expires) {
		return e.BadRequestError("This GitHub sign-in expired. Try again.", nil)
	}
	if err := scheduledNamespaceAccess(e.App, pending.namespace, e.Auth, true); err != nil {
		return err
	}
	event := activityEvent{
		Namespace: pending.namespace, Action: activityExplicitActions["POST github/connections/complete"],
		ResourceType: "namespace", ResourceID: pending.namespace,
	}
	activityUser(e, &event)
	defer func() {
		if result != nil {
			event.Result, event.ErrorCode = "failed", "connection_failed"
			_ = writeActivity(e.App, event)
		}
	}()
	conf, err := githubApp(e.App)
	if err != nil {
		return apis.NewApiError(503, "GitHub isn't configured by the operator.", nil)
	}
	ctx, cancel := context.WithTimeout(e.Request.Context(), 45*time.Second)
	defer cancel()
	tokens, err := github.ExchangeUserCode(ctx, conf.ClientID, conf.ClientSecret, body.Code, conf.RedirectURL, pending.verifier)
	if err != nil {
		return e.BadRequestError("GitHub authorization failed. Try again.", nil)
	}
	account, err := github.User(ctx, tokens.AccessToken)
	if err != nil {
		return e.BadRequestError("The GitHub account couldn't be read. Try again.", nil)
	}
	var saved *core.Record
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := scheduledNamespaceAccess(tx, pending.namespace, e.Auth, true); err != nil {
			return err
		}
		collection, err := tx.FindCollectionByNameOrId("github_connections")
		if err != nil {
			return err
		}
		saved, err = tx.FindFirstRecordByFilter("github_connections", "namespace = {:ns} && user = {:u}", dbx.Params{"ns": pending.namespace, "u": user})
		if err != nil {
			saved = core.NewRecord(collection)
			saved.Set("namespace", pending.namespace)
			saved.Set("user", user)
		}
		saved.Set("account_id", strconv.FormatInt(account.ID, 10))
		saved.Set("account_login", account.Login)
		saved.Set("account_type", account.Type)
		saved.Set("avatar_url", account.AvatarURL)
		saved.Set("access_token", tokens.AccessToken)
		saved.Set("refresh_token", tokens.RefreshToken)
		setGitHubExpiry(saved, "expires_at", tokens.AccessExpiresAt)
		setGitHubExpiry(saved, "refresh_expires_at", tokens.RefreshExpiresAt)
		saved.Set("revoked_at", "")
		if err := tx.Save(saved); err != nil {
			return err
		}
		event.ResourceType, event.ResourceID, event.ResourceName = "github_connection", saved.Id, account.Login
		event.Result, event.Details = "succeeded", map[string]any{"account": account.Login}
		return writeActivity(tx, event)
	})
	if err != nil {
		return err
	}
	ns, err := e.App.FindRecordById("namespaces", pending.namespace)
	if err != nil {
		return apis.NewNotFoundError("Namespace not found.", nil)
	}
	needsInstall, installURL := false, ""
	if installations, installErr := github.Installations(ctx, tokens.AccessToken); installErr == nil && len(installations) == 0 {
		needsInstall = true
		installURL = github.WebBase + "/apps/" + conf.Slug + "/installations/new?state=" + url.QueryEscape(pending.namespace)
	}
	return e.JSON(200, map[string]any{
		"namespace": pending.namespace, "connection": githubConnectionView(e.App, ns, saved, user),
		"needs_install": needsInstall, "install_url": installURL,
	})
}

func (p *Platform) deleteGitHubConnection(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "writers")
	if err != nil {
		return err
	}
	var event *activityEvent
	err = e.App.RunInTransaction(func(tx core.App) error {
		if err := scheduledNamespaceAccess(tx, ns.Id, e.Auth, true); err != nil {
			return err
		}
		connection, err := tx.FindRecordById("github_connections", e.Request.PathValue("connection"))
		if err != nil || connection.GetString("namespace") != ns.Id {
			return apis.NewNotFoundError("Connection not found.", nil)
		}
		event = &activityEvent{
			Namespace: ns.Id, Action: activityExplicitActions["DELETE namespaces/{id}/github/connections/{connection}"],
			ResourceType: "github_connection", ResourceID: connection.Id, ResourceName: connection.GetString("account_login"),
			Result: "succeeded",
		}
		activityUser(e, event)
		if err := tx.Delete(connection); err != nil {
			return err
		}
		return writeActivity(tx, *event)
	})
	if err != nil {
		if event != nil {
			event.Result, event.ErrorCode = "failed", "disconnect_failed"
			_ = writeActivity(e.App, *event)
		}
		return err
	}
	return e.NoContent(204)
}

func (p *Platform) listGitHubConnections(e *core.RequestEvent) error {
	ns, err := secretNamespace(e, "readers")
	if err != nil {
		return err
	}
	rows, err := e.App.FindAllRecords("github_connections", dbx.HashExp{"namespace": ns.Id})
	if err != nil {
		return err
	}
	conf, confErr := githubApp(e.App)
	available := confErr == nil
	installURL := ""
	if available {
		installURL = github.WebBase + "/apps/" + conf.Slug + "/installations/new?state=" + url.QueryEscape(ns.Id)
	}
	viewer := principalUserID(e.Auth)
	items := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		items = append(items, githubConnectionView(e.App, ns, row, viewer))
	}
	return e.JSON(200, map[string]any{"available": available, "install_url": installURL, "items": items})
}

func githubConnectionView(app core.App, ns, connection *core.Record, viewer string) map[string]any {
	revoked := !connection.GetDateTime("revoked_at").IsZero()
	live := !revoked && connection.GetString("access_token_sealed") != "" && hasNamespaceAccess(app, ns, connection.GetString("user"), "writers")
	return map[string]any{
		"id": connection.Id, "account_login": connection.GetString("account_login"),
		"account_type": connection.GetString("account_type"), "avatar_url": connection.GetString("avatar_url"),
		"user": connection.GetString("user"), "live": live, "revoked": revoked,
		"mine": viewer != "" && viewer == connection.GetString("user"),
	}
}

// liveGitHubConnections is the namespace's usable authorizations: not revoked, with a token,
// and belonging to someone who is still a writer.
func liveGitHubConnections(app core.App, namespaceID string) []*core.Record {
	ns, err := app.FindRecordById("namespaces", namespaceID)
	if err != nil {
		return nil
	}
	rows, err := app.FindAllRecords("github_connections", dbx.HashExp{"namespace": namespaceID})
	if err != nil {
		return nil
	}
	out := make([]*core.Record, 0, len(rows))
	for _, row := range rows {
		if !row.GetDateTime("revoked_at").IsZero() || row.GetString("access_token_sealed") == "" {
			continue
		}
		if !hasNamespaceAccess(app, ns, row.GetString("user"), "writers") {
			continue
		}
		out = append(out, row)
	}
	return out
}

// githubUserToken returns a usable access token, refreshing it five minutes before it expires.
// A rejected refresh revokes the connection; a network failure leaves it alone.
func githubUserToken(ctx context.Context, app core.App, connection *core.Record) (string, error) {
	access, err := sealedValue(app, connection, "access_token")
	if err != nil {
		return "", err
	}
	expires := connection.GetDateTime("expires_at")
	if access == "" {
		return "", errGitHubReconnect
	}
	if expires.IsZero() || expires.Time().After(time.Now().Add(5*time.Minute)) {
		return access, nil
	}
	githubRefreshMu.Lock()
	defer githubRefreshMu.Unlock()
	// Another request may have refreshed while this one waited.
	if fresh, err := app.FindRecordById("github_connections", connection.Id); err == nil {
		connection = fresh
	}
	access, err = sealedValue(app, connection, "access_token")
	if err == nil && access != "" {
		expires = connection.GetDateTime("expires_at")
		if expires.IsZero() || expires.Time().After(time.Now().Add(5*time.Minute)) {
			return access, nil
		}
	}
	return githubRefreshLocked(ctx, app, connection)
}

// githubUserTokenForce refreshes even when the token looks fresh. A 401 from GitHub is the
// only reason to call it.
func githubUserTokenForce(ctx context.Context, app core.App, connection *core.Record) (string, error) {
	githubRefreshMu.Lock()
	defer githubRefreshMu.Unlock()
	if fresh, err := app.FindRecordById("github_connections", connection.Id); err == nil {
		connection = fresh
	}
	return githubRefreshLocked(ctx, app, connection)
}

// githubRefreshLocked rotates the tokens. The caller holds githubRefreshMu.
func githubRefreshLocked(ctx context.Context, app core.App, connection *core.Record) (string, error) {
	refresh, err := sealedValue(app, connection, "refresh_token")
	if err != nil || refresh == "" {
		return "", errGitHubReconnect
	}
	conf, err := githubApp(app)
	if err != nil {
		return "", err
	}
	tokens, err := github.RefreshUserToken(ctx, conf.ClientID, conf.ClientSecret, refresh)
	if err != nil {
		if errors.Is(err, github.ErrBadRefreshToken) {
			connection.Set("revoked_at", types.NowDateTime())
			connection.Set("access_token", "")
			connection.Set("refresh_token", "")
			_ = app.Save(connection)
			return "", errGitHubReconnect
		}
		return "", err
	}
	connection.Set("access_token", tokens.AccessToken)
	if tokens.RefreshToken != "" {
		connection.Set("refresh_token", tokens.RefreshToken)
	}
	setGitHubExpiry(connection, "expires_at", tokens.AccessExpiresAt)
	setGitHubExpiry(connection, "refresh_expires_at", tokens.RefreshExpiresAt)
	if err := app.Save(connection); err != nil {
		return "", err
	}
	return tokens.AccessToken, nil
}

func githubUnauthorized(err error) bool {
	var apiErr *github.APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == 401
}

func setGitHubExpiry(record *core.Record, field string, at time.Time) {
	if at.IsZero() {
		record.Set(field, "")
		return
	}
	record.Set(field, at.UTC().Format(types.DefaultDateLayout))
}

func parseGitHubID(value string) (int64, error) {
	id, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid GitHub ID")
	}
	return id, nil
}
