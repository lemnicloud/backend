package platform

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tests"
)

// fakeTurnstile stands in for Cloudflare's siteverify. A token "ok:<action>" passes for
// that action, "ok" passes with no action (like Cloudflare's test keys), anything else fails.
type fakeTurnstile struct {
	mu    sync.Mutex
	calls []map[string]string
	down  bool
}

func newFakeTurnstile(t *testing.T) *fakeTurnstile {
	t.Helper()
	f := &fakeTurnstile{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.calls = append(f.calls, map[string]string{"secret": r.Form.Get("secret"), "response": r.Form.Get("response"), "remoteip": r.Form.Get("remoteip")})
		down := f.down
		f.mu.Unlock()
		if down {
			http.Error(w, "unavailable", http.StatusBadGateway)
			return
		}
		token := r.Form.Get("response")
		switch {
		case token == "ok":
			_, _ = w.Write([]byte(`{"success": true, "error-codes": []}`))
		case strings.HasPrefix(token, "ok:"):
			_, _ = w.Write([]byte(`{"success": true, "action": "` + strings.TrimPrefix(token, "ok:") + `", "error-codes": []}`))
		default:
			_, _ = w.Write([]byte(`{"success": false, "error-codes": ["invalid-input-response"]}`))
		}
	}))
	previous := turnstileVerifyURL
	turnstileVerifyURL = srv.URL
	t.Cleanup(func() { turnstileVerifyURL = previous; srv.Close() })
	return f
}

func (f *fakeTurnstile) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

const testTurnstileKeys = `{"site_key": "site-123", "secret_key": "secret-456"}`

func TestCaptcha(t *testing.T) {
	fake := newFakeTurnstile(t)
	headers := map[string]string{}
	factory := func(on bool) func(testing.TB) *tests.TestApp {
		return func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			if _, err := newUser(t, app, "alice"); err != nil {
				t.Fatal(err)
			}
			if on {
				setConfig(t, app, turnstileConfigKey, testTurnstileKeys)
			}
			return app
		}
	}
	login := `{"identity": "alice@example.com", "password": "correct horse battery"}`
	signup := `{"email": "new@example.com", "password": "correct horse battery", "passwordConfirm": "correct horse battery", "handle": "newbie", "name": "New Person"}`
	refused := []string{"security check"}
	scenarios := []tests.ApiScenario{
		{Name: "off: sign in without a token", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), TestAppFactory: factory(false), ExpectedStatus: 200, ExpectedContent: []string{`"token"`}},
		{Name: "off: sign up without a token", Method: http.MethodPost, URL: "/api/collections/users/records", Body: strings.NewReader(signup), TestAppFactory: factory(false), ExpectedStatus: 200, ExpectedContent: []string{`"handle":"newbie"`}},
		{Name: "off: no site key", Method: http.MethodGet, URL: "/api/auth/captcha", TestAppFactory: factory(false), ExpectedStatus: 200, ExpectedContent: []string{`{"site_key":""}`}},

		{Name: "on: the site key, never the secret", Method: http.MethodGet, URL: "/api/auth/captcha", TestAppFactory: factory(true), ExpectedStatus: 200, ExpectedContent: []string{`{"site_key":"site-123"}`}, NotExpectedContent: []string{"secret-456"}},
		{Name: "on: sign in without a token", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: sign in with a failing token", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), Headers: map[string]string{captchaHeader: "nope"}, TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: sign in with a sign-up token", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), Headers: map[string]string{captchaHeader: "ok:signup"}, TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: sign in with a sign-in token", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), Headers: map[string]string{captchaHeader: "ok:login"}, TestAppFactory: factory(true), ExpectedStatus: 200, ExpectedContent: []string{`"token"`}},
		{Name: "on: a test-key token has no action", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password", Body: strings.NewReader(login), Headers: map[string]string{captchaHeader: "ok"}, TestAppFactory: factory(true), ExpectedStatus: 200, ExpectedContent: []string{`"token"`}},
		{Name: "on: sign up without a token", Method: http.MethodPost, URL: "/api/collections/users/records", Body: strings.NewReader(signup), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: sign up with a token", Method: http.MethodPost, URL: "/api/collections/users/records", Body: strings.NewReader(signup), Headers: map[string]string{captchaHeader: "ok:signup"}, TestAppFactory: factory(true), ExpectedStatus: 200, ExpectedContent: []string{`"handle":"newbie"`}},
		{Name: "on: password reset for an account, without a token", Method: http.MethodPost, URL: "/api/collections/users/request-password-reset", Body: strings.NewReader(`{"email": "alice@example.com"}`), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: password reset for no account answers the same", Method: http.MethodPost, URL: "/api/collections/users/request-password-reset", Body: strings.NewReader(`{"email": "nobody@example.com"}`), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: password reset with a token", Method: http.MethodPost, URL: "/api/collections/users/request-password-reset", Body: strings.NewReader(`{"email": "alice@example.com"}`), Headers: map[string]string{captchaHeader: "ok:password-reset"}, TestAppFactory: factory(true), ExpectedStatus: 204},
		{Name: "on: verification email without a token", Method: http.MethodPost, URL: "/api/collections/users/request-verification", Body: strings.NewReader(`{"email": "alice@example.com"}`), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: verification email for a signed-in user", Method: http.MethodPost, URL: "/api/collections/users/request-verification", Body: strings.NewReader(`{"email": "alice@example.com"}`), Headers: headers, TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := factory(true)(t)
			headers["Authorization"] = userToken(t, app, "alice")
			return app
		}, ExpectedStatus: 204},
		{Name: "on: the collection id is covered too", Method: http.MethodPost, URL: "/api/collections/{users}/auth-with-password", Body: strings.NewReader(login), TestAppFactory: factory(true), ExpectedStatus: 400, ExpectedContent: refused},
		{Name: "on: operators create users without a token", Method: http.MethodPost, URL: "/api/collections/users/records", Body: strings.NewReader(signup), Headers: headers, TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := factory(true)(t)
			headers["Authorization"] = superuserToken(t, app)
			return app
		}, ExpectedStatus: 200, ExpectedContent: []string{`"handle":"newbie"`}},
		{Name: "on: superusers sign in without a token", Method: http.MethodPost, URL: "/api/collections/_superusers/auth-with-password", Body: strings.NewReader(`{"identity": "ops@example.com", "password": "0123456789abcdef"}`), TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := factory(true)(t)
			superuserToken(t, app)
			return app
		}, ExpectedStatus: 200, ExpectedContent: []string{`"token"`}},
	}
	for _, s := range scenarios {
		url, build := s.URL, s.TestAppFactory
		s.TestAppFactory = func(t testing.TB) *tests.TestApp {
			app := build(t)
			users, _ := app.FindCollectionByNameOrId("users")
			s.URL = strings.ReplaceAll(url, "{users}", users.Id)
			return app
		}
		s.Test(t)
		delete(headers, "Authorization")
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	for _, call := range fake.calls {
		if call["secret"] != "secret-456" || call["remoteip"] == "" {
			t.Fatalf("siteverify got %v, want the secret and the visitor's address", call)
		}
	}
}

func TestCaptchaUnavailable(t *testing.T) {
	fake := newFakeTurnstile(t)
	fake.down = true
	(&tests.ApiScenario{
		Name: "Cloudflare unreachable refuses", Method: http.MethodPost, URL: "/api/collections/users/auth-with-password",
		Body:    strings.NewReader(`{"identity": "alice@example.com", "password": "correct horse battery"}`),
		Headers: map[string]string{captchaHeader: "ok:login"},
		TestAppFactory: func(t testing.TB) *tests.TestApp {
			app := newApp(t)
			if _, err := newUser(t, app, "alice"); err != nil {
				t.Fatal(err)
			}
			setConfig(t, app, turnstileConfigKey, testTurnstileKeys)
			return app
		},
		ExpectedStatus: 503, ExpectedContent: []string{"unavailable right now"},
	}).Test(t)
	if fake.count() != 1 {
		t.Fatalf("siteverify calls = %d, want 1", fake.count())
	}
}

func TestCaptchaConfig(t *testing.T) {
	app := newApp(t)
	col, _ := app.FindCollectionByNameOrId("platform_config")
	for _, c := range []struct{ scope, value string }{
		{"global", `{"site_key": "site"}`},
		{"global", `{"site_key": " ", "secret_key": "secret"}`},
		{"global", `"site"`},
		{"runner:abc", testTurnstileKeys},
	} {
		r := core.NewRecord(col)
		r.Set("key", turnstileConfigKey)
		r.Set("scope", c.scope)
		r.Set("value", c.value)
		if err := app.Save(r); err == nil {
			t.Fatalf("saved %s %s, want it refused", c.scope, c.value)
		}
	}
	setConfig(t, app, turnstileConfigKey, testTurnstileKeys)
	if runnerConfigKey(turnstileConfigKey) {
		t.Fatal("runners must not get the captcha secret")
	}
}
