package pbauth

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func (p *Provider) Authorize(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Referrer-Policy", "no-referrer")
	if len(e.Request.URL.RawQuery) > 16<<10 {
		return oauthError(e, invalidRequest)
	}
	q, err := url.ParseQuery(e.Request.URL.RawQuery)
	if e.Request.Method == http.MethodPost {
		q, err = tokenForm(e.Request)
	}
	if err != nil || !validParams(q) || len(q.Get("state")) > maxState {
		return oauthError(e, invalidRequest)
	}
	if wait := p.wait(e, q.Get("client_id")); wait != 0 {
		return rateLimited(e, wait)
	}
	client, err := p.authorizeClient(e, q.Get("client_id"), q.Get("redirect_uri"))
	if err != nil {
		return oauthError(e, err)
	}
	redirect := q.Get("redirect_uri")
	if !matchingCallback(client, redirect) {
		return oauthError(e, invalidRequest)
	}
	state := q.Get("state")
	decline := func(code protocolError) error {
		return e.Redirect(http.StatusFound, callbackURL(redirect, p.config.Issuer, state, "", string(code)))
	}
	if q.Get("response_type") == "" || (q.Has("response_mode") && q.Get("response_mode") != "query") {
		return decline(invalidRequest)
	}
	if q.Has("request_uri") {
		return decline("request_uri_not_supported")
	}
	if q.Has("request") {
		return decline("request_not_supported")
	}
	if q.Get("response_type") != "code" {
		return decline("unsupported_response_type")
	}
	challenge := q.Get("code_challenge")
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(challenge)
	if q.Get("code_challenge_method") != "S256" || err != nil || len(decoded) != 32 || len(challenge) != 43 {
		return decline(invalidRequest)
	}
	scopes := strings.Fields(q.Get("scope"))
	identity := slices.Contains(scopes, "openid")
	var resources []string
	if identity {
		if !p.identityEnabled(e.App) || q.Has("resource") || !slices.Equal(scopes, intersect(scopes, identityScopes)) ||
			!slices.Equal(scopes, intersect(scopes, client.GetStringSlice("scopes"))) {
			return decline(invalidScope)
		}
		if len(q.Get("nonce")) > 1024 {
			return decline(invalidRequest)
		}
		for _, prompt := range strings.Fields(q.Get("prompt")) {
			if !slices.Contains([]string{"none", "login", "consent"}, prompt) ||
				prompt == "none" && q.Get("prompt") != "none" {
				return decline(invalidRequest)
			}
		}
		if q.Has("max_age") {
			age, err := strconv.ParseInt(q.Get("max_age"), 10, 32)
			if err != nil || age < 0 {
				return decline(invalidRequest)
			}
		}
		resources = []string{identityResource}
	} else {
		if len(scopes) == 0 {
			scopes = p.config.Scopes[:min(1, len(p.config.Scopes))]
		}
		if len(scopes) == 0 || !slices.Equal(scopes, intersect(scopes, p.config.Scopes)) ||
			!slices.Equal(scopes, intersect(scopes, client.GetStringSlice("scopes"))) {
			return decline(invalidScope)
		}
		resources, err = p.resourceNames(q["resource"], client.GetStringSlice("resources"))
		if err != nil || len(resources) == 0 {
			return decline(invalidTarget)
		}
	}
	key, err := digestKey(e.App)
	if err != nil {
		return oauthError(e, err)
	}
	record, err := newRecord(e.App, requestCollection)
	if err != nil {
		return oauthError(e, err)
	}
	handle, binding := randomValue(), randomValue()
	record.Set("client", client.Id)
	record.Set("handle", key.digest("handle", handle))
	record.Set("binding", key.digest("binding", binding))
	record.Set("redirect_uri", redirect)
	record.Set("challenge", challenge)
	record.Set("scopes", scopes)
	record.Set("resources", resources)
	record.Set("state", state)
	record.Set("nonce", q.Get("nonce"))
	record.Set("prompt", q.Get("prompt"))
	record.Set("max_age", q.Get("max_age"))
	record.Set("expires", time.Now().UTC().Add(requestLifetime))
	if err := e.App.Save(record); err != nil {
		return oauthError(e, err)
	}
	http.SetCookie(e.Response, &http.Cookie{
		Name: "oauth_" + handle, Value: binding, Path: "/api/oauth/consent/" + handle,
		MaxAge: int(requestLifetime.Seconds()), HttpOnly: true, Secure: strings.HasPrefix(p.config.Issuer, "https://"),
		SameSite: http.SameSiteLaxMode,
	})
	return e.Redirect(http.StatusFound, strings.Replace(p.config.ConsentURL, "{handle}", handle, 1))
}

func findClient(app core.App, id string) (*core.Record, error) {
	if id == "" || len(id) > 512 {
		return nil, invalidClient
	}
	record, err := app.FindFirstRecordByData(clientCollection, "client_id", id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && record.GetBool("disabled") {
		return nil, invalidClient
	}
	return record, err
}

func (p *Provider) pendingConsent(app core.App, key digester, handle, binding string) (*core.Record, *core.Record, error) {
	record, err := app.FindFirstRecordByData(requestCollection, "handle", key.digest("handle", handle))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil, invalidRequest
	case err != nil:
		return nil, nil, err
	case record.GetBool("decided"), !record.GetDateTime("expires").Time().After(time.Now()),
		!equalSecret(record.GetString("binding"), key.digest("binding", binding)):
		return nil, nil, invalidRequest
	}
	client, err := app.FindRecordById(clientCollection, record.GetString("client"))
	if err != nil {
		return nil, nil, err
	}
	if client.GetBool("disabled") || !matchingCallback(client, record.GetString("redirect_uri")) {
		return nil, nil, invalidClient
	}
	return record, client, nil
}

func (p *Provider) Consent(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	e.Response.Header().Set("Referrer-Policy", "no-referrer")
	handle := e.Request.PathValue("handle")
	if !opaqueValue(handle) {
		return oauthError(e, invalidRequest)
	}
	cookie, err := e.Request.Cookie("oauth_" + handle)
	if err != nil || !opaqueValue(cookie.Value) {
		return oauthError(e, invalidRequest)
	}
	key, err := digestKey(e.App)
	if err != nil {
		return oauthError(e, err)
	}
	if e.Request.Method == http.MethodGet {
		record, client, err := p.pendingConsent(e.App, key, handle, cookie.Value)
		if err != nil {
			return oauthError(e, err)
		}
		scopes, err := readList(record, "scopes")
		if err != nil {
			return oauthError(e, err)
		}
		resources, err := readList(record, "resources")
		if err != nil {
			return oauthError(e, err)
		}
		identity := containsResource(resources, identityResource)
		prompt := record.GetString("prompt")
		reject := func(reason string) error {
			return consentResponse(e, callbackURL(record.GetString("redirect_uri"), p.config.Issuer, record.GetString("state"), "", reason))
		}
		if e.Auth == nil || e.Auth.Collection().Name != p.config.Users || (identity && loginRequired(record, loginTime(e, key))) {
			if prompt == "none" {
				return reject("login_required")
			}
			out := p.consentClient(e.App, client, record.GetString("redirect_uri"))
			out["login_required"] = true
			return e.JSON(http.StatusOK, out)
		}
		auto := false
		if identity {
			resources = []string{}
			if p.accountActive(e.Auth) && !slices.Contains(strings.Fields(prompt), "consent") {
				auto, err = identityRemembered(e.App, e.Auth, client, scopes)
				if err != nil {
					return oauthError(e, err)
				}
			}
			if prompt == "none" && !auto {
				return reject("consent_required")
			}
		}

		var choices any
		if p.config.Choices != nil && len(resources) != 0 {
			choices, err = p.config.Choices(e.App, e.Auth, client)
			if err != nil {
				return oauthError(e, err)
			}
		}
		out := p.consentClient(e.App, client, record.GetString("redirect_uri"))
		out["choices"], out["scopes"], out["resources"] = choices, intersect(scopes, client.GetStringSlice("scopes")), intersect(resources, client.GetStringSlice("resources"))
		out["can_approve"], out["auto_approve"] = p.accountActive(e.Auth), auto
		return e.JSON(http.StatusOK, out)
	}

	if e.Auth == nil || e.Auth.Collection().Name != p.config.Users {
		return oauthError(e, invalidRequest)
	}
	var decision Decision
	if !decodeDecision(e, &decision) || decision.Approve == nil {
		return oauthError(e, invalidRequest)
	}
	var callback string
	err = e.App.RunInTransaction(func(tx core.App) error {
		record, client, err := p.pendingConsent(tx, key, handle, cookie.Value)
		if err != nil {
			return err
		}
		uri, state := record.GetString("redirect_uri"), record.GetString("state")
		record.Set("decided", true)
		if !*decision.Approve {
			callback = callbackURL(uri, p.config.Issuer, state, "", "access_denied")
			return tx.Save(record)
		}
		user, err := tx.FindRecordById(p.config.Users, e.Auth.Id)
		if err != nil {
			return err
		}
		if !p.accountActive(user) {
			return protocolError("access_denied")
		}
		scopes, err := readList(record, "scopes")
		if err != nil {
			return err
		}
		scopes = intersect(scopes, client.GetStringSlice("scopes"))
		if len(decision.Scopes) == 0 || !slices.Equal(decision.Scopes, intersect(decision.Scopes, scopes)) {
			return invalidScope
		}
		resources, err := readList(record, "resources")
		if err != nil {
			return err
		}
		if !slices.Equal(resources, intersect(resources, clientGrantValues(client, "resources"))) {
			return invalidTarget
		}
		identity := containsResource(resources, identityResource)
		if identity {
			authenticated := loginTime(e, key)
			if loginRequired(record, authenticated) {
				return protocolError("login_required")
			}
			if !slices.Equal(scopes, decision.Scopes) {
				return invalidScope
			}
			if record.GetString("prompt") == "none" {
				remembered, err := identityRemembered(tx, user, client, scopes)
				if err != nil {
					return err
				}
				if !remembered {
					return protocolError("consent_required")
				}
			}
			record.Set("auth_time", authenticated)
		}
		connection, err := connect(tx, user, client, decision.Scopes, resources)
		if err != nil {
			return err
		}
		session, err := newRecord(tx, sessionCollection)
		if err != nil {
			return err
		}
		session.Set("connection", connection.Id)
		if p.config.Approve != nil && !identity {
			if err := p.config.Approve(tx, user, client, connection, decision); err != nil {
				return err
			}
		}
		if err := tx.Save(session); err != nil {
			return err
		}
		code := randomValue()
		record.Set("session", session.Id)
		record.Set("scopes", decision.Scopes)
		record.Set("code", key.digest("code", code))
		record.Set("code_expires", time.Now().UTC().Add(codeLifetime))
		callback = callbackURL(uri, p.config.Issuer, state, code, "")
		return tx.Save(record)
	})
	if err != nil {
		return oauthError(e, err)
	}
	http.SetCookie(e.Response, &http.Cookie{Name: cookie.Name, Path: "/api/oauth/consent/" + handle, MaxAge: -1,
		HttpOnly: true, Secure: strings.HasPrefix(p.config.Issuer, "https://"), SameSite: http.SameSiteLaxMode})
	return consentResponse(e, callback)
}

func activeConnection(app core.App, userID, clientID string) (*core.Record, error) {
	return app.FindFirstRecordByFilter(connectionCollection, "user = {:user} && client = {:client}",
		dbx.Params{"user": userID, "client": clientID})
}

func connect(app core.App, user, client *core.Record, scopes, resources []string) (*core.Record, error) {
	connection, err := activeConnection(app, user.Id, client.Id)
	if errors.Is(err, sql.ErrNoRows) {
		connection, err = newRecord(app, connectionCollection)
	}
	if err != nil {
		return nil, err
	}
	if connection.GetBool("revoked") {
		if err := app.Delete(connection); err != nil {
			return nil, err
		}
		connection, err = newRecord(app, connectionCollection)
		if err != nil {
			return nil, err
		}
	}
	connection.Set("user", user.Id)
	connection.Set("client", client.Id)
	connection.Set("scopes", scopes)
	connection.Set("resources", resources)
	return connection, app.Save(connection)
}

func exactRedirect(client *core.Record, redirect string, q url.Values) bool {
	return matchingCallback(client, redirect) && (!q.Has("redirect_uri") || q.Get("redirect_uri") == redirect)
}
