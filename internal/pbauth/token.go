package pbauth

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

func tokenForm(r *http.Request) (url.Values, error) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/x-www-form-urlencoded" || r.URL.RawQuery != "" {
		return nil, invalidRequest
	}
	if err := r.ParseForm(); err != nil || !validParams(r.PostForm) {
		return nil, invalidRequest
	}
	return r.PostForm, nil
}

func authenticateClient(app core.App, r *http.Request, form url.Values) (*core.Record, error) {
	if form.Has("client_assertion") || form.Has("client_assertion_type") {
		return nil, invalidClient
	}
	id, secret := form.Get("client_id"), form.Get("client_secret")
	if header := r.Header.Get("Authorization"); header != "" {
		username, password, ok := r.BasicAuth()
		if !ok || form.Has("client_id") || form.Has("client_secret") || len(r.Header.Values("Authorization")) != 1 {
			return nil, invalidClient
		}
		var err error
		id, err = url.QueryUnescape(username)
		if err != nil {
			return nil, invalidClient
		}
		secret, err = url.QueryUnescape(password)
		if err != nil {
			return nil, invalidClient
		}
	}
	client, err := findClient(app, id)
	if err != nil {
		return nil, err
	}
	if client.GetString("preset") != "web" {
		if r.Header.Get("Authorization") != "" || form.Has("client_secret") {
			return nil, invalidClient
		}
		return client, nil
	}
	expected, err := clientSecret(app, client)
	if err != nil {
		return nil, err
	}
	if expected == "" || !equalSecret(secret, expected) {
		return nil, invalidClient
	}
	return client, nil
}

type issuance struct {
	session *core.Record
	// kept is a confidential client's refresh token, returned again instead of a new one, and
	// keptValue its value.
	kept                                *core.Record
	keptValue                           string
	scopes                              []string
	resources                           []string
	deadline                            time.Time
	identityRequest, client, connection *core.Record
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	Scope        string `json:"scope"`
}

func (p *Provider) Token(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Pragma", "no-cache")
	form, err := tokenForm(e.Request)
	if err != nil {
		return oauthError(e, err)
	}
	id := form.Get("client_id")
	if username, _, ok := e.Request.BasicAuth(); ok {
		id, _ = url.QueryUnescape(username)
	}
	if wait := p.wait(e, id); wait != 0 {
		return rateLimited(e, wait)
	}
	key, err := digestKey(e.App)
	if err != nil {
		return oauthError(e, err)
	}
	var response *tokenResponse
	err = e.App.RunInTransaction(func(tx core.App) error {
		client, err := authenticateClient(tx, e.Request, form)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		var issue *issuance
		switch form.Get("grant_type") {
		case "authorization_code":
			issue, err = p.redeem(tx, key, client, form, now)
		case "refresh_token":
			issue, err = p.refresh(tx, key, client, form, now)
		case "":
			return invalidRequest
		default:
			return protocolError("unsupported_grant_type")
		}
		// A nil issuance after a replay commits the session revocation.
		if err != nil || issue == nil {
			return err
		}
		response, err = p.issueTokens(tx, key, issue, now)
		return err
	})
	if err != nil {
		return oauthError(e, err)
	}
	if response == nil {
		return oauthError(e, invalidGrant)
	}
	return e.JSON(http.StatusOK, response)
}

func (p *Provider) redeem(app core.App, key digester, client *core.Record, form url.Values, now time.Time) (*issuance, error) {
	if !opaqueValue(form.Get("code")) || !validVerifier(form.Get("code_verifier")) {
		return nil, invalidGrant
	}
	record, err := lookup(app, requestCollection, "code", key.digest("code", form.Get("code")))
	if err != nil {
		return nil, err
	}
	if record.GetString("client") != client.Id || !exactRedirect(client, record.GetString("redirect_uri"), form) ||
		!equalSecret(record.GetString("challenge"), oauth2.S256ChallengeFromVerifier(form.Get("code_verifier"))) {
		return nil, invalidGrant
	}
	resources, err := readList(record, "resources")
	if err != nil {
		return nil, err
	}
	if form.Has("resource") {
		requested, err := p.resourceNames(form["resource"], resources)
		if err != nil || len(requested) != len(resources) {
			return nil, invalidTarget
		}
	}
	session, connection, err := p.liveSession(app, record.GetString("session"), client.Id)
	if err != nil {
		return nil, err
	}
	if record.GetBool("redeemed") {
		return nil, revokeSession(app, session)
	}
	if !record.GetDateTime("code_expires").Time().After(now) {
		return nil, invalidGrant
	}
	issue, err := authority(client, session, connection, record)
	if err != nil {
		return nil, err
	}
	if containsResource(issue.resources, identityResource) {
		if !p.identityEnabled(app) {
			return nil, invalidGrant
		}
		issue.identityRequest, issue.client, issue.connection = record, client, connection
	}
	record.Set("redeemed", true)
	return issue, app.Save(record)
}

func (p *Provider) refresh(app core.App, key digester, client *core.Record, form url.Values, now time.Time) (*issuance, error) {
	token, err := findToken(app, key, form.Get("refresh_token"))
	if err != nil {
		return nil, err
	}
	if token.GetString("kind") != "refresh" {
		return nil, invalidGrant
	}
	session, connection, err := p.liveSession(app, token.GetString("session"), client.Id)
	if err != nil {
		return nil, err
	}
	if token.GetBool("spent") {
		return nil, revokeSession(app, session)
	}
	if !token.GetDateTime("expires").Time().After(now) {
		return nil, invalidGrant
	}
	issue, err := authority(client, session, connection, token)
	if err != nil {
		return nil, err
	}
	if !issue.deadline.After(now) {
		return nil, invalidGrant
	}
	if form.Has("scope") {
		requested := strings.Fields(form.Get("scope"))
		if len(requested) == 0 || !slices.Equal(requested, intersect(requested, issue.scopes)) {
			return nil, invalidScope
		}
		issue.scopes = requested
	}
	if form.Has("resource") {
		resources, err := p.resourceNames(form["resource"], issue.resources)
		if err != nil {
			return nil, err
		}
		issue.resources = resources
	}
	// A confidential client keeps its refresh token: it must authenticate to use it, so OAuth
	// 2.1 doesn't require rotation, and Google's clients such as Gemini expect the same token
	// back. issueTokens extends it. A public client's token is spent and replaced.
	if client.GetString("preset") == "web" {
		issue.kept, issue.keptValue = token, form.Get("refresh_token")
		return issue, nil
	}
	token.Set("spent", true)
	return issue, app.Save(token)
}

func lookup(app core.App, collection, field, value string) (*core.Record, error) {
	record, err := app.FindFirstRecordByData(collection, field, value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, invalidGrant
	}
	return record, err
}

func (p *Provider) liveSession(app core.App, sessionID, clientID string) (*core.Record, *core.Record, error) {
	session, err := app.FindRecordById(sessionCollection, sessionID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && session.GetBool("revoked") {
		return nil, nil, invalidGrant
	}
	if err != nil {
		return nil, nil, err
	}
	connection, err := app.FindRecordById(connectionCollection, session.GetString("connection"))
	if errors.Is(err, sql.ErrNoRows) ||
		err == nil && (connection.GetBool("revoked") || connection.GetString("client") != clientID) {
		return nil, nil, invalidGrant
	}
	if err != nil {
		return nil, nil, err
	}
	user, err := app.FindRecordById(p.config.Users, connection.GetString("user"))
	if errors.Is(err, sql.ErrNoRows) || err == nil && !p.accountActive(user) {
		return nil, nil, invalidGrant
	}
	return session, connection, err
}

func authority(client, session, connection, source *core.Record) (*issuance, error) {
	scopes, err := delegatedList(source, connection, client, "scopes")
	if err != nil {
		return nil, err
	}
	resources, err := delegatedList(source, connection, client, "resources")
	if err != nil {
		return nil, err
	}
	if len(scopes) == 0 || len(resources) == 0 {
		return nil, invalidGrant
	}
	return &issuance{session: session, scopes: scopes, resources: resources,
		deadline: session.GetDateTime("created").Time().Add(refreshMax)}, nil
}

func delegatedList(source, connection, client *core.Record, field string) ([]string, error) {
	issued, err := readList(source, field)
	if err != nil {
		return nil, err
	}
	allowed, err := readList(connection, field)
	if err != nil {
		return nil, err
	}
	return intersect(intersect(issued, allowed), clientGrantValues(client, field)), nil
}

func clientGrantValues(client *core.Record, field string) []string {
	values := client.GetStringSlice(field)
	if field == "resources" && slices.Contains(client.GetStringSlice("scopes"), "openid") {
		return append(values, identityResource)
	}
	return values
}

func (p *Provider) issueTokens(app core.App, key digester, issue *issuance, now time.Time) (*tokenResponse, error) {
	save := func(kind, prefix string, expires time.Time) (string, error) {
		value := prefix + randomValue()
		record, err := newRecord(app, tokenCollection)
		if err != nil {
			return "", err
		}
		record.Set("kind", kind)
		record.Set("session", issue.session.Id)
		record.Set("digest", key.digest("token", value))
		record.Set("expires", expires)
		record.Set("scopes", issue.scopes)
		record.Set("resources", issue.resources)
		return value, app.Save(record)
	}
	accessUntil := now.Add(min(accessLifetime, issue.deadline.Sub(now)))
	access, err := save("access", "ac_oat_", accessUntil)
	if err != nil {
		return nil, err
	}
	var refresh, idToken string
	if issue.identityRequest != nil {
		idToken, err = p.idToken(app, issue.client, issue.identityRequest, issue.connection, access, now)
	} else if issue.kept != nil {
		refresh = issue.keptValue
		issue.kept.Set("expires", now.Add(min(refreshIdle, issue.deadline.Sub(now))))
		err = app.Save(issue.kept)
	} else {
		refresh, err = save("refresh", "ac_ort_", now.Add(min(refreshIdle, issue.deadline.Sub(now))))
	}
	if err != nil {
		return nil, err
	}
	issue.session.Set("last_used_at", now)
	if err := app.Save(issue.session); err != nil {
		return nil, err
	}
	return &tokenResponse{AccessToken: access, RefreshToken: refresh, IDToken: idToken, TokenType: "Bearer",
		ExpiresIn: int(accessUntil.Sub(now).Seconds()), Scope: strings.Join(issue.scopes, " ")}, nil
}

func validVerifier(value string) bool {
	if len(value) < 43 || len(value) > 128 {
		return false
	}
	for _, c := range value {
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.ContainsRune("-._~", c)) {
			return false
		}
	}
	return true
}

func opaqueValue(value string) bool {
	if len(value) != 43 {
		return false
	}
	_, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil
}

func findToken(app core.App, key digester, value string) (*core.Record, error) {
	if len(value) != 50 || (!strings.HasPrefix(value, "ac_oat_") && !strings.HasPrefix(value, "ac_ort_")) ||
		!opaqueValue(value[7:]) {
		return nil, invalidGrant
	}
	return lookup(app, tokenCollection, "digest", key.digest("token", value))
}

func revokeSession(app core.App, session *core.Record) error {
	session.Set("revoked", true)
	return app.Save(session)
}

func (p *Provider) Revoke(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	form, err := tokenForm(e.Request)
	if err != nil || form.Get("token") == "" {
		return oauthError(e, invalidRequest)
	}
	key, err := digestKey(e.App)
	if err != nil {
		return oauthError(e, err)
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		client, err := authenticateClient(tx, e.Request, form)
		if err != nil {
			return err
		}
		token, err := findToken(tx, key, form.Get("token"))
		if errors.Is(err, invalidGrant) {
			return nil
		}
		if err != nil {
			return err
		}
		session, err := tx.FindRecordById(sessionCollection, token.GetString("session"))
		if err != nil {
			return err
		}
		connection, err := tx.FindRecordById(connectionCollection, session.GetString("connection"))
		if err != nil {
			return err
		}
		if connection.GetString("client") != client.Id || session.GetBool("revoked") {
			return nil
		}
		if token.GetString("kind") == "refresh" {
			return revokeSession(tx, session)
		}
		token.Set("spent", true)
		return tx.Save(token)
	})
	if err != nil {
		return oauthError(e, err)
	}
	return e.NoContent(http.StatusOK)
}
