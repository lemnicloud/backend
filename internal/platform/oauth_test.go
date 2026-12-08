package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

func TestOAuthTokenCore(t *testing.T) {
	app := newApp(t)
	user, err := newUser(t, app, "oauth-user")
	if err != nil {
		t.Fatal(err)
	}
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
	admin := superuserToken(t, app)
	signIn := userToken(t, app, "oauth-user")

	call := func(method, path, contentType, auth, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	response := func(rec *httptest.ResponseRecorder, status int) map[string]string {
		t.Helper()
		if rec.Code != status {
			t.Fatalf("HTTP status %d, want %d: %s", rec.Code, status, rec.Body)
		}
		out := map[string]string{}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		for field, value := range raw {
			var text string
			if json.Unmarshal(value, &text) == nil {
				out[field] = text
			}
		}
		return out
	}

	const clientsPath = "/api/collections/oauth_clients/records"
	const callback = "https://status.example.test/callback?source=angelbase"
	const resource = "https://angelbase.ai.id/api"
	payload := `{"name":"Status dashboard","preset":"web","redirect_uris":"` + callback + `","scopes":["namespaces:read","namespaces:write"],"resources":["api"]}`
	client := response(call("POST", clientsPath, "application/json", admin, payload, nil), 200)
	clientID, clientPath := client["client_id"], clientsPath+"/"+client["id"]
	secret := client["client_secret"]
	if len(secret) < 32 || clientID == "" || client["source"] != "admin" || client["client_secret_sealed"] != "" {
		t.Fatal("client credentials did not round-trip through dashboard creation")
	}
	stored, err := app.FindRecordById("oauth_clients", client["id"])
	if err != nil || stored.GetString("client_secret") != "" || stored.GetString("client_secret_sealed") == "" ||
		strings.Contains(stored.GetString("client_secret_sealed"), secret) {
		t.Fatal("client secret is not stored exclusively as ciphertext")
	}
	if actual := response(call("PATCH", clientPath, "application/json", admin, `{"name":"Dashboard"}`, nil), 200)["client_secret"]; actual != secret {
		t.Fatal("updating an unrelated field changed the secret")
	}
	rotated := response(call("PATCH", clientPath, "application/json", admin, `{"client_secret":""}`, nil), 200)["client_secret"]
	if rotated == secret || len(rotated) < 32 ||
		response(call("GET", clientPath, "application/json", admin, "", nil), 200)["client_secret"] != rotated {
		t.Fatal("clearing the dashboard secret did not rotate it")
	}
	if rec := call("GET", clientPath, "application/json", signIn, "", nil); rec.Code < 400 || strings.Contains(rec.Body.String(), rotated) {
		t.Fatal("an ordinary user could read a client registration")
	}
	meta := response(call("GET", "/.well-known/oauth-authorization-server", "", "", "", nil), 200)
	if meta["issuer"] != "https://angelbase.ai.id" || meta["token_endpoint"] != meta["issuer"]+"/oauth/token" ||
		meta["logo_uri"] != meta["issuer"]+"/icon-512x512.png" {
		t.Fatalf("unexpected metadata: %v", meta)
	}
	resourceMeta := response(call("GET", "/.well-known/oauth-protected-resource/mcp", "", "", "", nil), 200)
	if resourceMeta["resource"] != meta["issuer"]+"/mcp" || resourceMeta["resource_name"] != "angelbase" ||
		resourceMeta["resource_policy_uri"] != meta["issuer"]+"/privacy" || resourceMeta["resource_tos_uri"] != meta["issuer"]+"/tos" {
		t.Fatalf("unexpected protected resource metadata: %v", resourceMeta)
	}
	verifier := oauth2.GenerateVerifier()
	// Gemini sends a state of over 1 KB. It comes back unchanged.
	clientState := strings.Repeat("Gemini-state_", 100)
	authParams := url.Values{"client_id": {clientID}, "redirect_uri": {callback}, "response_type": {"code"},
		"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
		"scope": {"namespaces:read namespaces:write"}, "state": {clientState}, "resource": {resource}}
	bad := authParams.Get("redirect_uri") + "&other=1"
	authParams.Set("redirect_uri", bad)
	if rec := call("GET", "/oauth/authorize?"+authParams.Encode(), "", "", "", nil); rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Fatal("unregistered callback was accepted")
	}
	authParams.Set("redirect_uri", callback)
	authParams.Set("state", strings.Repeat("s", 4097))
	if rec := call("GET", "/oauth/authorize?"+authParams.Encode(), "", "", "", nil); rec.Code != 400 || rec.Header().Get("Location") != "" {
		t.Fatal("an overlong state was accepted")
	}
	authParams.Set("state", clientState)

	authorize := func() string {
		t.Helper()
		rec := call("GET", "/oauth/authorize?"+authParams.Encode(), "", "", "", nil)
		cookies := rec.Result().Cookies()
		if rec.Code != 302 || len(cookies) != 1 || !cookies[0].Secure || !cookies[0].HttpOnly {
			t.Fatalf("authorize status %d, cookies %d", rec.Code, len(cookies))
		}
		handle := strings.TrimPrefix(rec.Header().Get("Location"), "/app/consent/")
		path := "/api/oauth/consent/" + handle
		decision := `{"approve":true,"scopes":["namespaces:read"],"data":{"all_namespaces":true}}`
		response(call("POST", path, "application/json", signIn, decision, nil), 400)
		response(call("GET", path, "", signIn, "", cookies[0]), 200)
		approved := response(call("POST", path, "application/json", signIn, decision, cookies[0]), 200)
		response(call("POST", path, "application/json", signIn, decision, cookies[0]), 400)
		redirect, err := url.Parse(approved["redirect_uri"])
		if err != nil {
			t.Fatal(err)
		}
		query := redirect.Query()
		if redirect.Host != "status.example.test" || query.Get("source") != "angelbase" ||
			query.Get("state") != clientState || query.Get("iss") != meta["issuer"] || query.Get("code") == "" {
			t.Fatal("callback did not carry the validated authorization")
		}
		return query.Get("code")
	}
	tokenCall := func(form url.Values, status int) map[string]string {
		t.Helper()
		form.Set("client_id", clientID)
		form.Set("client_secret", rotated)
		return response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", form.Encode(), nil), status)
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "code": {authorize()}, "redirect_uri": {callback},
		"code_verifier": {verifier}, "resource": {resource}, "client_id": {clientID}, "client_secret": {secret}}
	response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", exchange.Encode(), nil), 400)
	exchange.Set("code_verifier", oauth2.GenerateVerifier())
	if failure := tokenCall(exchange, 400); failure["error"] != "invalid_grant" {
		t.Fatal(failure)
	}
	exchange.Set("code_verifier", verifier)
	exchange.Set("resource", "https://angelbase.ai.id/mcp")
	if failure := tokenCall(exchange, 400); failure["error"] != "invalid_target" {
		t.Fatal(failure)
	}
	exchange.Set("resource", resource)
	first := tokenCall(exchange, 200)
	if first["scope"] != "namespaces:read" || !strings.HasPrefix(first["access_token"], "ac_oat_") ||
		!strings.HasPrefix(first["refresh_token"], "ac_ort_") {
		t.Fatal("wrong token type or approved scope")
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {first["refresh_token"]}}
	refresh.Set("scope", "namespaces:write")
	if failure := tokenCall(refresh, 400); failure["error"] != "invalid_scope" {
		t.Fatal(failure)
	}
	refresh.Del("scope")
	// A confidential client keeps its refresh token, as Gemini expects.
	second := tokenCall(refresh, 200)
	if second["refresh_token"] != first["refresh_token"] || second["access_token"] == first["access_token"] {
		t.Fatal("a confidential client's refresh token was rotated")
	}
	tokenCall(refresh, 200)

	exchange.Set("code", authorize())
	another := tokenCall(exchange, 200)
	tokenCall(exchange, 400)
	refresh.Set("refresh_token", another["refresh_token"])
	tokenCall(refresh, 400)

	exchange.Set("code", authorize())
	result := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			result <- call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", exchange.Encode(), nil)
		}()
	}
	left, right := <-result, <-result
	if left.Code > right.Code {
		left, right = right, left
	}
	concurrent := response(left, 200)
	response(right, 400)
	refresh.Set("refresh_token", concurrent["refresh_token"])
	tokenCall(refresh, 400)

	exchange.Set("code", authorize())
	final := tokenCall(exchange, 200)
	rec := call("POST", "/oauth/revoke", "application/x-www-form-urlencoded", "",
		url.Values{"token": {final["refresh_token"]}, "client_id": {clientID}, "client_secret": {rotated}}.Encode(), nil)
	if rec.Code != 200 {
		t.Fatalf("revoke status %d: %s", rec.Code, rec.Body)
	}
	refresh.Set("refresh_token", final["refresh_token"])
	tokenCall(refresh, 400)

	exchange.Set("code", authorize())
	credential := tokenCall(exchange, 200)
	exchange.Set("code", authorize())
	response(call("PATCH", clientPath, "application/json", admin, `{"redirect_uris":"https://status.example.test/new"}`, nil), 200)
	response(call("PATCH", clientPath, "application/json", admin, `{"redirect_uris":"`+callback+`"}`, nil), 200)
	tokenCall(exchange, 400)
	refresh.Set("refresh_token", credential["refresh_token"])
	response(call("PATCH", clientPath, "application/json", admin, `{"disabled":true}`, nil), 200)
	tokenCall(refresh, 400)
	response(call("PATCH", clientPath, "application/json", admin, `{"disabled":false}`, nil), 200)
	credential = tokenCall(refresh, 200)
	refresh.Set("refresh_token", credential["refresh_token"])
	response(call("PATCH", clientPath, "application/json", admin, `{"scopes":["namespaces:write"]}`, nil), 200)
	response(call("PATCH", clientPath, "application/json", admin, `{"scopes":["namespaces:read","namespaces:write"]}`, nil), 200)
	tokenCall(refresh, 400)

	native := response(call("POST", clientsPath, "application/json", admin,
		`{"name":"Native","preset":"native","redirect_uris":"http://127.0.0.1/callback","scopes":["namespaces:read"],"resources":["api"]}`, nil), 200)
	if native["client_secret"] != "" {
		t.Fatal("a public client was issued a secret")
	}
	nativeCallback := "http://127.0.0.1:49153/callback"
	nativeAuthorize := url.Values{"client_id": {native["client_id"]}, "redirect_uri": {nativeCallback},
		"response_type": {"code"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)},
		"code_challenge_method": {"S256"}, "scope": {"namespaces:read"}, "resource": {resource}}
	started := call("GET", "/oauth/authorize?"+nativeAuthorize.Encode(), "", "", "", nil)
	if started.Code != 302 || len(started.Result().Cookies()) != 1 {
		t.Fatal("native client could not use a dynamically selected loopback port")
	}
	nativeHandle := strings.TrimPrefix(started.Header().Get("Location"), "/app/consent/")
	nativeResult := response(call("POST", "/api/oauth/consent/"+nativeHandle, "application/json", signIn,
		`{"approve":true,"scopes":["namespaces:read"],"data":{"all_namespaces":true}}`, started.Result().Cookies()[0]), 200)
	nativeRedirect, err := url.Parse(nativeResult["redirect_uri"])
	if err != nil || nativeRedirect.Host != "127.0.0.1:49153" {
		t.Fatal("native callback did not preserve the requested loopback port")
	}
	publicExchange := url.Values{"grant_type": {"authorization_code"}, "client_id": {native["client_id"]},
		"code": {nativeRedirect.Query().Get("code")}, "redirect_uri": {nativeCallback}, "code_verifier": {verifier}, "resource": {resource}}
	publicTokens := response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", publicExchange.Encode(), nil), 200)
	// A public client's refresh token rotates, and reusing a spent one revokes its family.
	publicRefresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {native["client_id"]}, "refresh_token": {publicTokens["refresh_token"]}}
	renewed := response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", publicRefresh.Encode(), nil), 200)
	if renewed["refresh_token"] == publicTokens["refresh_token"] || !strings.HasPrefix(renewed["refresh_token"], "ac_ort_") {
		t.Fatal("a public client's refresh did not rotate")
	}
	response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", publicRefresh.Encode(), nil), 400)
	publicRefresh.Set("refresh_token", renewed["refresh_token"])
	response(call("POST", "/oauth/token", "application/x-www-form-urlencoded", "", publicRefresh.Encode(), nil), 400)

	exchange.Set("code", authorize())
	user.Set("approved", false)
	if err := app.Save(user); err != nil {
		t.Fatal(err)
	}
	tokenCall(exchange, 400)
	if count, err := app.CountRecords("activity_events"); err != nil || count != 0 {
		t.Fatalf("OAuth protocol operations recorded namespace activity: %d, %v", count, err)
	}
}
