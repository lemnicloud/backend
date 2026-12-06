package platform

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

// Gemini registers itself for its own callbacks, under the operator's name, and gets the
// same client back when it registers again. Other callbacks are refused.
func TestOAuthDynamicRegistration(t *testing.T) {
	app := newApp(t)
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
	call := func(method, path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	type registration struct {
		ClientID      string   `json:"client_id"`
		ClientSecret  string   `json:"client_secret"`
		ClientName    string   `json:"client_name"`
		Callbacks     []string `json:"redirect_uris"`
		AuthMethod    string   `json:"token_endpoint_auth_method"`
		Error         string   `json:"error"`
		Description   string   `json:"error_description"`
		SecretExpires *int     `json:"client_secret_expires_at"`
	}
	register := func(body any, status int) registration {
		t.Helper()
		raw, _ := json.Marshal(body)
		rec := call("POST", "/oauth/register", "application/json", string(raw))
		if rec.Code != status {
			t.Fatalf("register status %d, want %d: %s", rec.Code, status, rec.Body)
		}
		var out registration
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	geminiCallbacks := func(id string) []string {
		var out []string
		for _, host := range []string{"oauth-redirect-sandbox", "oauth-redirect-test", "oauth-redirect"} {
			for _, path := range []string{"r", "a"} {
				out = append(out, "https://"+host+".googleusercontent.com/"+path+"/user_bound_custom-mcp-"+id)
			}
		}
		return out
	}
	// The request Gemini sends, as other MCP servers have logged it.
	gemini := func(id string) map[string]any {
		return map[string]any{"client_name": "Google", "redirect_uris": geminiCallbacks(id),
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			"token_endpoint_auth_method": "client_secret_post"}
	}

	var meta map[string]any
	if err := json.Unmarshal(call("GET", "/.well-known/oauth-authorization-server", "", "").Body.Bytes(), &meta); err != nil ||
		meta["registration_endpoint"] != "https://angelbase.ai.id/oauth/register" {
		t.Fatalf("metadata does not advertise registration: %v", meta)
	}

	first := register(gemini("b8f94dcf8a92c256b772aedf"), 201)
	if first.ClientName != "Gemini" || first.AuthMethod != "client_secret_post" || len(first.ClientSecret) < 32 ||
		len(first.Callbacks) != 6 || !strings.HasPrefix(first.ClientID, "dcr-") || first.SecretExpires == nil || *first.SecretExpires != 0 {
		t.Fatalf("unexpected registration: %+v", first)
	}
	stored, err := app.FindFirstRecordByData("oauth_clients", "client_id", first.ClientID)
	if err != nil || stored.GetString("source") != "dcr" || stored.GetString("preset") != "web" ||
		strings.Join(stored.GetStringSlice("resources"), ",") != "mcp" || len(stored.GetStringSlice("scopes")) != 3 {
		t.Fatalf("registered client stored wrongly: %v", err)
	}
	if again := register(gemini("b8f94dcf8a92c256b772aedf"), 201); again.ClientID != first.ClientID || again.ClientSecret != first.ClientSecret {
		t.Fatal("a repeated registration created another client")
	}
	if other := register(gemini("0123456789abcdef"), 201); other.ClientID == first.ClientID {
		t.Fatal("another Gemini connection shared a client")
	}
	public := gemini("public1")
	public["token_endpoint_auth_method"] = "none"
	if client := register(public, 201); client.ClientSecret != "" || client.AuthMethod != "none" {
		t.Fatalf("a public registration got a secret: %+v", client)
	}
	omitted := gemini("omitted1")
	delete(omitted, "token_endpoint_auth_method")
	if client := register(omitted, 201); client.AuthMethod != "client_secret_basic" || client.ClientSecret == "" {
		t.Fatalf("an omitted auth method should default to client_secret_basic: %+v", client)
	}

	// The registered client can start an authorization with one of its callbacks.
	verifier := oauth2.GenerateVerifier()
	authorize := url.Values{"client_id": {first.ClientID}, "redirect_uri": {first.Callbacks[0]}, "response_type": {"code"},
		"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
		"scope": {"namespaces:read"}, "state": {strings.Repeat("s", 1100)}, "resource": {"https://angelbase.ai.id/mcp"}}
	if rec := call("GET", "/oauth/authorize?"+authorize.Encode(), "", ""); rec.Code != 302 {
		t.Fatalf("authorize status %d: %s", rec.Code, rec.Body)
	}

	prefix := "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-"
	for name, callbacks := range map[string][]string{
		"another project":   {"https://oauth-redirect.googleusercontent.com/r/attacker-project"},
		"dot segments":      {prefix + "x/../../r/attacker-project"},
		"encoded dots":      {prefix + "x/%2e%2e/%2e%2e/r/attacker"},
		"a query":           {prefix + "x?next=https://evil.example"},
		"a fragment":        {prefix + "x#y"},
		"no ID":             {prefix},
		"plain HTTP":        {"http://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-x"},
		"another host":      {"https://evil.example/r/user_bound_custom-mcp-x"},
		"one bad of two":    {prefix + "x", "https://evil.example/callback"},
		"too many":          append(geminiCallbacks("a"), geminiCallbacks("b")...),
		"no callbacks":      {},
		"a long ID":         {prefix + strings.Repeat("a", 129)},
		"a lookalike host":  {"https://oauth-redirect.googleusercontent.com.evil.example/r/user_bound_custom-mcp-x"},
		"a userinfo prefix": {"https://oauth-redirect.googleusercontent.com@evil.example/r/user_bound_custom-mcp-x"},
	} {
		body := gemini("unused")
		body["redirect_uris"] = callbacks
		if refused := register(body, 400); refused.Error != "invalid_redirect_uri" || refused.Description == "" {
			t.Fatalf("%s: %+v", name, refused)
		}
	}
	for name, change := range map[string]map[string]any{
		"client credentials": {"grant_types": []string{"client_credentials"}},
		"no code grant":      {"grant_types": []string{"refresh_token"}},
		"implicit":           {"response_types": []string{"token"}},
		"a JWT method":       {"token_endpoint_auth_method": "private_key_jwt"},
		"wrong types":        {"redirect_uris": "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-x"},
	} {
		body := gemini("unused")
		for key, value := range change {
			body[key] = value
		}
		if refused := register(body, 400); refused.Error != "invalid_client_metadata" {
			t.Fatalf("%s: %+v", name, refused)
		}
	}
	if rec := call("POST", "/oauth/register", "application/x-www-form-urlencoded", "redirect_uris=x"); rec.Code != 400 {
		t.Fatalf("a form body was accepted: %d", rec.Code)
	}
	if count, err := app.CountRecords("oauth_clients", dbx.HashExp{"source": "dcr"}); err != nil || count != 4 {
		t.Fatalf("%d registered clients, want 4: %v", count, err)
	}

	// A disabled client isn't handed out again, or replaced.
	stored.Set("disabled", true)
	if err := app.Save(stored); err != nil {
		t.Fatal(err)
	}
	if refused := register(gemini("b8f94dcf8a92c256b772aedf"), 400); refused.Error != "invalid_client_metadata" {
		t.Fatalf("a disabled client was registered again: %+v", refused)
	}

	// Without entries, registration is off.
	setting, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.dcr_clients'")
	if err != nil {
		t.Fatal(err)
	}
	setting.Set("value", []any{})
	if err := app.Save(setting); err != nil {
		t.Fatal(err)
	}
	if rec := call("POST", "/oauth/register", "application/json", `{"redirect_uris":[]}`); rec.Code != 404 {
		t.Fatalf("registration without entries: %d", rec.Code)
	}
	meta = nil
	if err := json.Unmarshal(call("GET", "/.well-known/oauth-authorization-server", "", "").Body.Bytes(), &meta); err != nil || meta["registration_endpoint"] != nil {
		t.Fatalf("metadata advertises registration without entries: %v", meta)
	}
}

// Grok registers one fixed callback. An entry's exact callbacks match it whole, and nothing
// that only starts with it.
func TestOAuthDynamicRegistrationExactCallback(t *testing.T) {
	app := newApp(t)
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
	call := func(method, path, contentType, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	const callback = "https://grok.com/connectors-oauth-exchange-code/"
	setting, err := app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.dcr_clients'")
	if err != nil {
		t.Fatal(err)
	}
	setting.Set("value", []any{
		map[string]any{"name": "Grok", "callbacks": []string{callback}},
		// A malformed exact callback drops its whole entry.
		map[string]any{"name": "Broken", "callbacks": []string{"http://evil.example/callback"}},
	})
	if err := app.Save(setting); err != nil {
		t.Fatal(err)
	}
	register := func(callbacks []string) (int, map[string]any) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"client_name": "Grok", "redirect_uris": callbacks,
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			"scope": "namespaces:read namespaces:write", "token_endpoint_auth_method": "none"})
		rec := call("POST", "/oauth/register", "application/json", string(raw))
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	status, client := register([]string{callback})
	if status != 201 || client["client_name"] != "Grok" || client["token_endpoint_auth_method"] != "none" {
		t.Fatalf("Grok registration: %d %v", status, client)
	}
	for _, refused := range [][]string{
		{callback + "x"}, {strings.TrimSuffix(callback, "/")}, {callback + "?next=https://evil.example"},
		{"https://grok.com.evil.example/connectors-oauth-exchange-code/"}, {"http://evil.example/callback"},
	} {
		if status, out := register(refused); status != 400 || out["error"] != "invalid_redirect_uri" {
			t.Fatalf("%v: %d %v", refused, status, out)
		}
	}
	verifier := oauth2.GenerateVerifier()
	authorize := url.Values{"client_id": {client["client_id"].(string)}, "redirect_uri": {callback}, "response_type": {"code"},
		"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
		"scope": {"namespaces:read"}, "state": {"s"}, "resource": {"https://angelbase.ai.id/mcp"}}
	if rec := call("GET", "/oauth/authorize?"+authorize.Encode(), "", ""); rec.Code != 302 {
		t.Fatalf("authorize status %d: %s", rec.Code, rec.Body)
	}

	// The root protected resource metadata describes MCP, for clients that look there first.
	var root, mcp map[string]any
	if err := json.Unmarshal(call("GET", "/.well-known/oauth-protected-resource", "", "").Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(call("GET", "/.well-known/oauth-protected-resource/mcp", "", "").Body.Bytes(), &mcp); err != nil {
		t.Fatal(err)
	}
	if root["resource"] != "https://angelbase.ai.id/mcp" || len(root) != len(mcp) {
		t.Fatalf("root metadata %v, MCP metadata %v", root, mcp)
	}
}
