package platform

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"golang.org/x/oauth2"
)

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

type oauthHarness struct {
	t    *testing.T
	app  core.App
	mux  http.Handler
	user string
}

func newOAuthHarness(t *testing.T) *oauthHarness {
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
	if _, err := newUser(t, app, "dcr-user"); err != nil {
		t.Fatal(err)
	}
	return &oauthHarness{t: t, app: app, mux: mux, user: userToken(t, app, "dcr-user")}
}

func (h *oauthHarness) call(method, path, contentType, auth, body string, cookie *http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", contentType)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rec := httptest.NewRecorder()
	h.mux.ServeHTTP(rec, req)
	return rec
}

func (h *oauthHarness) register(body any, status int) registration {
	h.t.Helper()
	raw, _ := json.Marshal(body)
	rec := h.call("POST", "/oauth/register", "application/json", "", string(raw), nil)
	if rec.Code != status {
		h.t.Fatalf("register status %d, want %d: %s", rec.Code, status, rec.Body)
	}
	var out registration
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

// consent starts an authorization for the client and returns what the consent page reads.
func (h *oauthHarness) consent(clientID, callback string) map[string]any {
	h.t.Helper()
	verifier := oauth2.GenerateVerifier()
	authorize := url.Values{"client_id": {clientID}, "redirect_uri": {callback}, "response_type": {"code"},
		"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)}, "code_challenge_method": {"S256"},
		"scope": {"namespaces:read"}, "state": {strings.Repeat("s", 1100)}, "resource": {"https://angelbase.ai.id/mcp"}}
	rec := h.call("GET", "/oauth/authorize?"+authorize.Encode(), "", "", "", nil)
	cookies := rec.Result().Cookies()
	if rec.Code != 302 || len(cookies) != 1 {
		h.t.Fatalf("authorize status %d: %s", rec.Code, rec.Body)
	}
	path := "/api/oauth/consent/" + strings.TrimPrefix(rec.Header().Get("Location"), "/app/consent/")
	rec = h.call("GET", path, "", h.user, "", cookies[0])
	if rec.Code != 200 {
		h.t.Fatalf("consent status %d: %s", rec.Code, rec.Body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		h.t.Fatal(err)
	}
	return out
}

func geminiCallbacks(id string) []string {
	var out []string
	for _, host := range []string{"oauth-redirect-sandbox", "oauth-redirect-test", "oauth-redirect"} {
		for _, path := range []string{"r", "a"} {
			out = append(out, "https://"+host+".googleusercontent.com/"+path+"/user_bound_custom-mcp-"+id)
		}
	}
	return out
}

// The request Gemini sends, as other MCP servers have logged it.
func geminiRegistration(id string) map[string]any {
	return map[string]any{"client_name": "Google", "redirect_uris": geminiCallbacks(id),
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": "client_secret_post"}
}

// Any client may register. One whose callbacks are all verified takes the verified name and
// gets the same client back when it registers again; any other keeps its own name, and the
// consent page warns about it.
func TestOAuthDynamicRegistration(t *testing.T) {
	h := newOAuthHarness(t)
	var meta map[string]any
	if err := json.Unmarshal(h.call("GET", "/.well-known/oauth-authorization-server", "", "", "", nil).Body.Bytes(), &meta); err != nil ||
		meta["registration_endpoint"] != "https://angelbase.ai.id/oauth/register" || meta["client_id_metadata_document_supported"] != true {
		t.Fatalf("metadata does not advertise registration and metadata documents: %v", meta)
	}

	first := h.register(geminiRegistration("b8f94dcf8a92c256b772aedf"), 201)
	if first.ClientName != "Gemini" || first.AuthMethod != "client_secret_post" || len(first.ClientSecret) < 32 ||
		len(first.Callbacks) != 6 || !strings.HasPrefix(first.ClientID, "dcr-") || first.SecretExpires == nil || *first.SecretExpires != 0 {
		t.Fatalf("unexpected registration: %+v", first)
	}
	stored, err := h.app.FindFirstRecordByData("oauth_clients", "client_id", first.ClientID)
	if err != nil || stored.GetString("source") != "dcr" || stored.GetString("preset") != "web" ||
		strings.Join(stored.GetStringSlice("resources"), ",") != "mcp" || len(stored.GetStringSlice("scopes")) != 3 {
		t.Fatalf("registered client stored wrongly: %v", err)
	}
	if again := h.register(geminiRegistration("b8f94dcf8a92c256b772aedf"), 201); again.ClientID != first.ClientID || again.ClientSecret != first.ClientSecret {
		t.Fatal("a repeated registration created another client")
	}
	if other := h.register(geminiRegistration("0123456789abcdef"), 201); other.ClientID == first.ClientID {
		t.Fatal("another Gemini connection shared a client")
	}
	public := geminiRegistration("public1")
	public["token_endpoint_auth_method"] = "none"
	if client := h.register(public, 201); client.ClientSecret != "" || client.AuthMethod != "none" {
		t.Fatalf("a public registration got a secret: %+v", client)
	}
	omitted := geminiRegistration("omitted1")
	delete(omitted, "token_endpoint_auth_method")
	if client := h.register(omitted, 201); client.AuthMethod != "client_secret_basic" || client.ClientSecret == "" {
		t.Fatalf("an omitted auth method should default to client_secret_basic: %+v", client)
	}
	page := h.consent(first.ClientID, first.Callbacks[0])
	if page["client_name"] != "Gemini" || page["verified"] != true || page["redirect_host"] != "oauth-redirect-sandbox.googleusercontent.com" {
		t.Fatalf("verified consent: %v", page)
	}

	// Callbacks nobody verified register under the client's own name, and the consent page
	// says so. Claiming a verified app's name doesn't borrow its verification.
	prefix := "https://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-"
	for name, callbacks := range map[string][]string{
		"another project":  {"https://oauth-redirect.googleusercontent.com/r/attacker-project"},
		"dot segments":     {prefix + "x/../../r/attacker-project"},
		"another host":     {"https://evil.example/r/user_bound_custom-mcp-x"},
		"one bad of two":   {prefix + "x", "https://evil.example/callback"},
		"no ID":            {prefix},
		"a long ID":        {prefix + strings.Repeat("a", 129)},
		"a lookalike host": {"https://oauth-redirect.googleusercontent.com.evil.example/r/user_bound_custom-mcp-x"},
	} {
		body := geminiRegistration("unused")
		body["client_name"] = "Gemini"
		body["redirect_uris"] = callbacks
		client := h.register(body, 201)
		if client.ClientName != "Gemini" {
			t.Fatalf("%s: %+v", name, client)
		}
		page := h.consent(client.ClientID, callbacks[len(callbacks)-1])
		if page["verified"] != false {
			t.Fatalf("%s: an unverified callback was called verified: %v", name, page)
		}
	}
	unnamed := geminiRegistration("unused")
	delete(unnamed, "client_name")
	unnamed["redirect_uris"] = []string{"https://agent.example/callback"}
	if client := h.register(unnamed, 201); client.ClientName != "agent.example" {
		t.Fatalf("a client without a name: %+v", client)
	}
	local := map[string]any{"client_name": "Local tool", "redirect_uris": []string{"http://127.0.0.1/callback"}, "token_endpoint_auth_method": "none"}
	if client := h.register(local, 201); client.AuthMethod != "none" {
		t.Fatalf("a public loopback client: %+v", client)
	}

	for name, callbacks := range map[string][]string{
		"a fragment":                 {prefix + "x#y"},
		"plain HTTP":                 {"http://oauth-redirect.googleusercontent.com/r/user_bound_custom-mcp-x"},
		"a confidential loopback":    {"http://127.0.0.1/callback"},
		"too many":                   append(geminiCallbacks("a"), geminiCallbacks("b")...),
		"no callbacks":               {},
		"a userinfo callback":        {"https://oauth-redirect.googleusercontent.com@evil.example/r/user_bound_custom-mcp-x"},
		"a code parameter":           {"https://agent.example/callback?code=1"},
		"whitespace in the callback": {"https://agent.example/call back"},
	} {
		body := geminiRegistration("unused")
		body["redirect_uris"] = callbacks
		if refused := h.register(body, 400); refused.Error != "invalid_redirect_uri" || refused.Description == "" {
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
		body := geminiRegistration("unused")
		for key, value := range change {
			body[key] = value
		}
		if refused := h.register(body, 400); refused.Error != "invalid_client_metadata" {
			t.Fatalf("%s: %+v", name, refused)
		}
	}
	if rec := h.call("POST", "/oauth/register", "application/x-www-form-urlencoded", "", "redirect_uris=x", nil); rec.Code != 400 {
		t.Fatalf("a form body was accepted: %d", rec.Code)
	}

	// A disabled client isn't handed out again, or replaced.
	stored.Set("disabled", true)
	if err := h.app.Save(stored); err != nil {
		t.Fatal(err)
	}
	if refused := h.register(geminiRegistration("b8f94dcf8a92c256b772aedf"), 400); refused.Error != "invalid_client_metadata" {
		t.Fatalf("a disabled client was registered again: %+v", refused)
	}
}

// Grok registers one fixed callback. An exact verified callback matches it whole, and nothing
// that only starts with it. Operators edit oauth.verified_callbacks to verify more.
func TestOAuthVerifiedCallbacks(t *testing.T) {
	h := newOAuthHarness(t)
	setting, err := h.app.FindFirstRecordByFilter("platform_config", "scope = 'global' && key = 'oauth.verified_callbacks'")
	if err != nil {
		t.Fatal("the migration did not seed oauth.verified_callbacks")
	}
	for _, key := range []string{"oauth.dcr_clients", "oauth.cimd_hosts"} {
		if n, err := h.app.CountRecords("platform_config", dbx.HashExp{"key": key}); err != nil || n != 0 {
			t.Fatalf("%s is still set", key)
		}
	}
	const callback = "https://grok.com/connectors-oauth-exchange-code/"
	register := func(callbacks []string) registration {
		return h.register(map[string]any{"client_name": "Grok", "redirect_uris": callbacks,
			"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
			"scope": "namespaces:read namespaces:write", "token_endpoint_auth_method": "none"}, 201)
	}
	grok := register([]string{callback})
	if page := h.consent(grok.ClientID, callback); page["client_name"] != "Grok" || page["verified"] != true || page["redirect_host"] != "grok.com" {
		t.Fatalf("Grok consent: %v", page)
	}
	for _, lookalike := range []string{callback + "x", "https://grok.com.evil.example/connectors-oauth-exchange-code/"} {
		client := register([]string{lookalike})
		if page := h.consent(client.ClientID, lookalike); page["verified"] != false {
			t.Fatalf("%s was called verified: %v", lookalike, page)
		}
	}

	// Without the entry, the same callback is no longer verified, but still connects.
	setting.Set("value", []any{
		map[string]any{"name": "Other", "callbacks": []string{"https://other.example/callback"}},
		// A malformed callback drops its whole entry.
		map[string]any{"name": "Broken", "callbacks": []string{callback, "http://evil.example/callback"}},
	})
	if err := h.app.Save(setting); err != nil {
		t.Fatal(err)
	}
	if page := h.consent(grok.ClientID, callback); page["verified"] != false || page["client_name"] != "Grok" {
		t.Fatalf("Grok without an entry: %v", page)
	}

	// The root protected resource metadata describes MCP, for clients that look there first.
	var root, mcp map[string]any
	if err := json.Unmarshal(h.call("GET", "/.well-known/oauth-protected-resource", "", "", "", nil).Body.Bytes(), &root); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(h.call("GET", "/.well-known/oauth-protected-resource/mcp", "", "", "", nil).Body.Bytes(), &mcp); err != nil {
		t.Fatal(err)
	}
	if root["resource"] != "https://angelbase.ai.id/mcp" || len(root) != len(mcp) {
		t.Fatalf("root metadata %v, MCP metadata %v", root, mcp)
	}
}
