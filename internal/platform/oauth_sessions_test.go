package platform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

// Two sessions of one connection, such as a laptop and a desktop, share the connection's
// namespaces: approving on one device applies to both, on every endpoint alike. Each session
// keeps the level it was issued.
func TestOAuthSessionsShareConnectionChoices(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "oauth-sessions")
	if err != nil {
		t.Fatal(err)
	}
	personal, err := app.FindFirstRecordByData("namespaces", "personal_for", user.Id)
	if err != nil {
		t.Fatal(err)
	}
	acme := mustCreate(t, app, "namespaces", map[string]any{"slug": "acme", "kind": "shared"})
	mustCreate(t, app, "namespace_members", map[string]any{"namespace": acme.Id, "user": user.Id, "role": "developer"})
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	mux, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	admin, signIn := superuserToken(t, app), userToken(t, app, "oauth-sessions")
	call := func(method, path, contentType, auth, body string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		for _, cookie := range cookies {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	decode := func(rec *httptest.ResponseRecorder, status int, out any) {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("HTTP %d, want %d: %s", rec.Code, status, rec.Body)
		}
		if out != nil {
			if err := json.Unmarshal(rec.Body.Bytes(), out); err != nil {
				t.Fatal(err)
			}
		}
	}

	var client struct {
		ClientID string `json:"client_id"`
	}
	decode(call("POST", "/api/collections/oauth_clients/records", "application/json", admin,
		`{"name":"Agent","preset":"native","redirect_uris":"http://127.0.0.1/cb","scopes":["namespaces:read","namespaces:write"],"resources":["api"]}`), 200, &client)
	const callback = "http://127.0.0.1:5000/cb"
	connect := func(scopes []string, namespaces string) string {
		t.Helper()
		verifier := oauth2.GenerateVerifier()
		q := url.Values{"client_id": {client.ClientID}, "redirect_uri": {callback}, "response_type": {"code"},
			"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
			"scope": {strings.Join(scopes, " ")}, "resource": {"https://angelbase.ai.id/api"}}
		start := call("GET", "/oauth/authorize?"+q.Encode(), "", "", "")
		if start.Code != http.StatusFound {
			t.Fatalf("authorize: %d %s", start.Code, start.Body)
		}
		handle := strings.TrimPrefix(start.Header().Get("Location"), "/app/consent/")
		scopesJSON, _ := json.Marshal(scopes)
		var approved struct {
			RedirectURI string `json:"redirect_uri"`
		}
		decode(call("POST", "/api/oauth/consent/"+handle, "application/json", signIn,
			fmt.Sprintf(`{"approve":true,"scopes":%s,"data":%s}`, scopesJSON, namespaces), start.Result().Cookies()[0]), 200, &approved)
		redirect, err := url.Parse(approved.RedirectURI)
		if err != nil {
			t.Fatal(err)
		}
		form := url.Values{"grant_type": {"authorization_code"}, "client_id": {client.ClientID},
			"code": {redirect.Query().Get("code")}, "redirect_uri": {callback}, "code_verifier": {verifier}}
		var tokens struct {
			AccessToken string `json:"access_token"`
		}
		decode(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", form.Encode()), 200, &tokens)
		return "Bearer " + tokens.AccessToken
	}
	listed := func(token string) []string {
		t.Helper()
		var page struct{ Items []struct{ Slug string } }
		decode(call("GET", "/api/collections/namespaces/records", "", token, ""), 200, &page)
		slugs := []string{}
		for _, item := range page.Items {
			slugs = append(slugs, item.Slug)
		}
		slices.Sort(slugs)
		return slugs
	}
	usage := func(ns *core.Record) string { return "/api/namespaces/" + ns.Id + "/usage" }
	network := func(ns *core.Record, name, cidr string) string {
		return fmt.Sprintf(`{"namespace":%q,"name":%q,"ip_range":%q,"region":%q}`, ns.Id, name, cidr, testRegion(t, app).Id)
	}

	laptop := connect([]string{"namespaces:read"}, `{"namespaces":["`+personal.Id+`"]}`)
	if got := listed(laptop); !slices.Equal(got, []string{"oauth-sessions"}) {
		t.Fatalf("laptop lists %v", got)
	}
	decode(call("GET", usage(acme), "", laptop, ""), 404, nil)

	// The desktop widens the connection. Both sessions now reach acme, on lists and routes alike.
	desktop := connect([]string{"namespaces:read", "namespaces:write"}, `{"namespaces":["`+personal.Id+`","`+acme.Id+`"]}`)
	for _, token := range []string{laptop, desktop} {
		if got := listed(token); !slices.Equal(got, []string{"acme", "oauth-sessions"}) {
			t.Fatalf("after widening, a session lists %v", got)
		}
		decode(call("GET", usage(acme), "", token, ""), 200, nil)
	}
	// The laptop keeps its Read level; the desktop was issued Write.
	decode(call("POST", "/api/collections/networks/records", "application/json", laptop, network(acme, "laptop", "10.71.0.0/24")), 403, nil)
	decode(call("POST", "/api/collections/networks/records", "application/json", desktop, network(acme, "desktop", "10.72.0.0/24")), 200, nil)

	// Narrowing on either device narrows both, again on every endpoint.
	connect([]string{"namespaces:read"}, `{"namespaces":["`+personal.Id+`"]}`)
	for _, token := range []string{laptop, desktop} {
		if got := listed(token); !slices.Equal(got, []string{"oauth-sessions"}) {
			t.Fatalf("after narrowing, a session lists %v", got)
		}
		decode(call("GET", usage(acme), "", token, ""), 404, nil)
	}
}
