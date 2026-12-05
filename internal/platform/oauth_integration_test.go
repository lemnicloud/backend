package platform

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

type oauthTestTransport struct{ local *url.URL }

func (transport oauthTestTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	local := request.Clone(request.Context())
	local.URL.Scheme, local.URL.Host = transport.local.Scheme, transport.local.Host
	local.Host = ""
	return http.DefaultTransport.RoundTrip(local)
}

type oauthHTTPFixture struct {
	app   *tests.TestApp
	http  *http.Client
	admin string
}

func newOAuthHTTPFixture(t *testing.T) oauthHTTPFixture {
	t.Helper()
	app := newApp(t)
	router, err := apis.NewRouter(app)
	if err != nil {
		t.Fatal(err)
	}
	if err := app.OnServe().Trigger(&core.ServeEvent{App: app, Router: router}); err != nil {
		t.Fatal(err)
	}
	handler, err := router.BuildMux()
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	local, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return oauthHTTPFixture{app, &http.Client{Jar: jar, Transport: oauthTestTransport{local}, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, superuserToken(t, app)}
}

func (f oauthHTTPFixture) call(t *testing.T, method, path, auth string, payload any, status int, result any) http.Header {
	t.Helper()
	var body io.Reader
	contentType := ""
	switch payload := payload.(type) {
	case nil:
	case url.Values:
		body = strings.NewReader(payload.Encode())
		contentType = "application/x-www-form-urlencoded"
	default:
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	req, err := http.NewRequestWithContext(t.Context(), method, oauthIssuer+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if auth != "" {
		if !strings.HasPrefix(auth, "Basic ") {
			auth = "Bearer " + auth
		}
		req.Header.Set("Authorization", auth)
	}
	res, err := f.http.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		t.Fatalf("%s %s -> %d, want %d: %s", method, req.URL.Path, res.StatusCode, status, msg)
	}
	if result != nil {
		if err := json.NewDecoder(res.Body).Decode(result); err != nil {
			t.Fatal(err)
		}
	}
	return res.Header.Clone()
}

func TestOAuthMCPClient(t *testing.T) {
	f := newOAuthHTTPFixture(t)
	service, _, _ := deployFixture(t, f.app, 1)
	user := userToken(t, f.app, "erin")
	const callback = "http://localhost:8787/callback"
	f.call(t, "POST", "/api/collections/oauth_clients/records", f.admin, map[string]any{
		"name": "MCP test", "client_id": "mcp-test", "preset": "mcp",
		"redirect_uris": callback, "resources": []string{"mcp"}, "scopes": oauthScopes,
	}, 200, nil)

	handler, err := mcpauth.NewAuthorizationCodeHandler(&mcpauth.AuthorizationCodeHandlerConfig{
		RedirectURL: callback, PreregisteredClient: &oauthex.ClientCredentials{ClientID: "mcp-test"}, Client: f.http,
		AuthorizationCodeFetcher: func(_ context.Context, args *mcpauth.AuthorizationArgs) (*mcpauth.AuthorizationResult, error) {
			request, err := url.Parse(args.URL)
			if err != nil {
				return nil, err
			}
			// The SDK merges scopes through a map, so their order varies.
			scopes, want := strings.Fields(request.Query().Get("scope")), slices.Clone(oauthScopes)
			slices.Sort(scopes)
			slices.Sort(want)
			if !slices.Equal(scopes, want) {
				t.Fatalf("MCP discovery requested scopes %v, want %v", scopes, want)
			}
			// A loopback callback matches on any port, but only on its registered path.
			wrongPath := *request
			params := wrongPath.Query()
			params.Set("redirect_uri", "http://localhost:8788/elsewhere")
			wrongPath.RawQuery = params.Encode()
			f.call(t, "GET", wrongPath.RequestURI(), "", nil, 400, nil)
			headers := f.call(t, "GET", request.RequestURI(), "", nil, 302, nil)
			path := "/api/oauth/consent/" + strings.TrimPrefix(headers.Get("Location"), "/app/consent/")
			var decision struct {
				Redirect string `json:"redirect_uri"`
			}
			f.call(t, "POST", path, user, map[string]any{
				"approve": true, "scopes": []string{"namespaces:read"},
				"data": map[string]any{"namespaces": []string{service.GetString("namespace")}},
			}, 200, &decision)
			redirect, err := url.Parse(decision.Redirect)
			if err != nil {
				return nil, err
			}
			q := redirect.Query()
			return &mcpauth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "OAuth MCP test", Version: "1"}, nil)
	session, err := client.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: oauthIssuer + mcpPath, HTTPClient: f.http, OAuthHandler: handler,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	res, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_abcli_read_command",
		Arguments: map[string]any{"args": []string{"service", "list"}}})
	if err != nil || res.IsError || len(res.Content) != 1 ||
		!strings.Contains(res.Content[0].(*mcp.TextContent).Text, service.Id) {
		t.Fatalf("OAuth MCP call failed: %+v, %v", res, err)
	}
	blocked, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_abcli_delete_command",
		Arguments: map[string]any{"args": []string{"service", "delete", service.Id, "--yes"}}})
	if err != nil || !blocked.IsError {
		t.Fatalf("Read token could delete a service: %+v, %v", blocked, err)
	}
	source, err := handler.TokenSource(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	token, err := source.Token()
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, "GET", "/api/collections/namespaces/records", token.AccessToken, nil, 401, nil)

	var refreshed struct {
		Access string `json:"access_token"`
	}
	refresh := url.Values{"grant_type": {"refresh_token"}, "client_id": {"mcp-test"},
		"refresh_token": {token.RefreshToken}, "resource": {oauthIssuer + "/mcp"}}
	refresh.Set("client_assertion", "test-assertion")
	refresh.Set("client_assertion_type", "urn:ietf:params:oauth:client-assertion-type:jwt-bearer")
	var rejected struct{ Error string }
	f.call(t, "POST", "/oauth/token", "", refresh, 400, &rejected)
	if rejected.Error != "invalid_client" {
		t.Fatalf("unsupported client authentication method got %q", rejected.Error)
	}
	refresh.Del("client_assertion")
	refresh.Del("client_assertion_type")
	f.call(t, "POST", "/oauth/token", "", refresh, 200, &refreshed)
	if refreshed.Access == "" || refreshed.Access == token.AccessToken {
		t.Fatal("refresh did not produce a new access token")
	}
	var connections []connectedApp
	f.call(t, "GET", "/api/account/connected-apps", user, nil, 200, &connections)
	if len(connections) != 1 || len(connections[0].Sessions) != 1 {
		t.Fatal("MCP connection or session was not listed")
	}
	f.call(t, "DELETE", "/api/account/connected-apps/"+connections[0].ID, user, nil, 204, nil)
	f.call(t, "GET", mcpPath, refreshed.Access, nil, 401, nil)
}

func TestOpenIDSignIn(t *testing.T) {
	f := newOAuthHTTPFixture(t)
	setConfig(t, f.app, "oauth.oidc_enabled", true)
	if _, err := newUser(t, f.app, "oidc"); err != nil {
		t.Fatal(err)
	}
	var user struct{ Token string }
	f.call(t, "POST", "/api/collections/users/auth-with-password", "", map[string]string{
		"identity": "oidc@example.com", "password": "correct horse battery",
	}, 200, &user)
	const callback = "https://status.example.test/callback"
	var client struct {
		Secret string `json:"client_secret"`
	}
	f.call(t, "POST", "/api/collections/oauth_clients/records", f.admin, map[string]any{
		"name": "Status", "client_id": "status", "preset": "web", "redirect_uris": callback, "scopes": []string{"openid", "profile"},
	}, 200, &client)
	verifier := oauth2.GenerateVerifier()
	q := url.Values{"client_id": {"status"}, "redirect_uri": {callback}, "response_type": {"code"}, "scope": {"openid profile"},
		"nonce": {"test-nonce"}, "code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"}}
	headers := f.call(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 302, nil)
	path := "/api/oauth/consent/" + strings.TrimPrefix(headers.Get("Location"), "/app/consent/")
	var start struct {
		LoginRequired bool `json:"login_required"`
	}
	f.call(t, "GET", path, user.Token, nil, 200, &start)
	if start.LoginRequired {
		t.Fatal("the password session proof was not accepted")
	}
	var decision struct {
		Redirect string `json:"redirect_uri"`
	}
	f.call(t, "POST", path, user.Token, map[string]any{"approve": true, "scopes": []string{"openid", "profile"}}, 200, &decision)
	redirect, err := url.Parse(decision.Redirect)
	if err != nil {
		t.Fatal(err)
	}
	var tokens struct {
		ID      string `json:"id_token"`
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
	}
	auth := "Basic " + base64.StdEncoding.EncodeToString([]byte("status:"+url.QueryEscape(client.Secret)))
	f.call(t, "POST", "/oauth/token", auth, url.Values{"grant_type": {"authorization_code"},
		"redirect_uri": {callback}, "code": {redirect.Query().Get("code")}, "code_verifier": {verifier}}, 200, &tokens)
	if tokens.Refresh != "" || tokens.ID == "" {
		t.Fatal("identity exchange returned the wrong token types")
	}
	var keys struct{ Keys []map[string]string }
	f.call(t, "GET", "/oauth/jwks.json", "", nil, 200, &keys)
	if len(keys.Keys) != 1 {
		t.Fatalf("unexpected JWKS size %d", len(keys.Keys))
	}
	decode := func(value string) []byte {
		t.Helper()
		raw, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	parse := func(value string) map[string]any {
		t.Helper()
		var out map[string]any
		if err := json.Unmarshal(decode(value), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	parts := strings.Split(tokens.ID, ".")
	if len(parts) != 3 {
		t.Fatal("invalid ID token")
	}
	signing := keys.Keys[0]
	key := &rsa.PublicKey{N: new(big.Int).SetBytes(decode(signing["n"])), E: int(new(big.Int).SetBytes(decode(signing["e"])).Int64())}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], decode(parts[2])); err != nil {
		t.Fatal(err)
	}
	claims := parse(parts[1])
	if parse(parts[0])["kid"] != signing["kid"] || claims["iss"] != oauthIssuer || claims["aud"] != "status" ||
		claims["nonce"] != "test-nonce" || claims["auth_time"].(float64) < float64(time.Now().Add(-time.Minute).Unix()) {
		t.Fatal("ID token did not bind the issuer, client, nonce and authentication time")
	}
	var info map[string]any
	f.call(t, "GET", "/oauth/userinfo", tokens.Access, nil, 200, &info)
	if info["sub"] != claims["sub"] || info["preferred_username"] != "oidc" || info["email"] != nil {
		t.Fatal("UserInfo returned unexpected identity claims")
	}
	f.call(t, "GET", "/api/collections/namespaces/records", tokens.Access, nil, 401, nil)
	q.Set("prompt", "none")
	headers = f.call(t, "GET", "/oauth/authorize?"+q.Encode(), "", nil, 302, nil)
	path = "/api/oauth/consent/" + strings.TrimPrefix(headers.Get("Location"), "/app/consent/")
	var remembered struct {
		Auto bool `json:"auto_approve"`
	}
	f.call(t, "GET", path, user.Token, nil, 200, &remembered)
	if !remembered.Auto {
		t.Fatal("a previously approved identity request was not remembered")
	}
}
