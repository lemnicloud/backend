package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
)

// Cloudflare Turnstile on the console's sign-in, sign-up, password reset and
// verification email requests. Operators set the keys in the global platform_config
// key auth.turnstile; without it nothing is checked. See docs/captcha.md.

const turnstileConfigKey = "auth.turnstile"

// captchaHeader carries the widget's token on the protected requests.
const captchaHeader = "X-Turnstile-Token"

// turnstileVerifyURL is Cloudflare's siteverify endpoint; tests point it at a stand-in.
var turnstileVerifyURL = "https://challenges.cloudflare.com/turnstile/v0/siteverify"

var turnstileClient = &http.Client{Timeout: 10 * time.Second}

type turnstileConfig struct {
	SiteKey   string `json:"site_key"`
	SecretKey string `json:"secret_key"`
}

func parseTurnstileConfig(raw string) (turnstileConfig, bool) {
	var c turnstileConfig
	if json.Unmarshal([]byte(raw), &c) != nil {
		return c, false
	}
	c.SiteKey, c.SecretKey = strings.TrimSpace(c.SiteKey), strings.TrimSpace(c.SecretKey)
	return c, c.SiteKey != "" && c.SecretKey != ""
}

// turnstile returns the configured keys, or ok false when the captcha is off.
func turnstile(app core.App) (turnstileConfig, bool) {
	raw := configRaw(app, turnstileConfigKey)
	if raw == "" {
		return turnstileConfig{}, false
	}
	return parseTurnstileConfig(raw)
}

// captchaAction names the protected request, or "" for any other request. The name is
// also the widget's action, so a token made for one form doesn't pass on another.
func captchaAction(e *core.RequestEvent) string {
	if e.Request.Method != http.MethodPost {
		return ""
	}
	parts := strings.Split(strings.Trim(e.Request.URL.Path, "/"), "/")
	if len(parts) < 4 || parts[0] != "api" || parts[1] != "collections" {
		return ""
	}
	if parts[2] != "users" {
		users, err := e.App.FindCachedCollectionByNameOrId("users")
		if err != nil || parts[2] != users.Id {
			return ""
		}
	}
	switch {
	case len(parts) == 4 && parts[3] == "records":
		// Operators create users at /_/ without a widget.
		if e.HasSuperuserAuth() {
			return ""
		}
		return "signup"
	case len(parts) == 4 && parts[3] == "auth-with-password":
		return "login"
	case len(parts) == 4 && parts[3] == "request-password-reset":
		return "password-reset"
	case len(parts) == 4 && parts[3] == "request-verification":
		// The console's resend button is for a signed-in user, to their own address.
		if e.Auth != nil {
			return ""
		}
		return "verification"
	}
	return ""
}

type turnstileResult struct {
	Success    bool     `json:"success"`
	Action     string   `json:"action"`
	ErrorCodes []string `json:"error-codes"`
}

func verifyTurnstile(ctx context.Context, secret, token, ip string) (turnstileResult, error) {
	form := url.Values{"secret": {secret}, "response": {token}}
	if ip != "" {
		form.Set("remoteip", ip)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, turnstileVerifyURL, strings.NewReader(form.Encode()))
	if err != nil {
		return turnstileResult{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := turnstileClient.Do(req)
	if err != nil {
		return turnstileResult{}, err
	}
	defer resp.Body.Close()
	var result turnstileResult
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("siteverify answered %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&result); err != nil {
		return result, err
	}
	return result, nil
}

// requireCaptcha refuses a protected request without a token Cloudflare accepts. It runs
// before PocketBase looks up the account, so the answer is the same for any address.
func requireCaptcha(e *core.RequestEvent) error {
	action := captchaAction(e)
	if action == "" {
		return e.Next()
	}
	config, on := turnstile(e.App)
	if !on {
		return e.Next()
	}
	token := strings.TrimSpace(e.Request.Header.Get(captchaHeader))
	if token == "" || len(token) > 2048 {
		return e.BadRequestError("Complete the security check, then try again.", nil)
	}
	result, err := verifyTurnstile(e.Request.Context(), config.SecretKey, token, e.RealIP())
	if err != nil {
		e.App.Logger().Warn("captcha check unavailable", "action", action, "error", err.Error())
		return e.Error(http.StatusServiceUnavailable, "The security check is unavailable right now. Try again in a moment.", nil)
	}
	// Cloudflare's test keys answer without an action.
	if !result.Success || (result.Action != "" && result.Action != action) {
		e.App.Logger().Info("captcha refused", "action", action, "codes", strings.Join(result.ErrorCodes, ","))
		return e.BadRequestError("The security check didn't pass. Try again.", nil)
	}
	return e.Next()
}

// captchaInfo gives the console the public site key, or "" when the captcha is off.
func captchaInfo(e *core.RequestEvent) error {
	config, on := turnstile(e.App)
	if !on {
		config = turnstileConfig{}
	}
	e.Response.Header().Set("Cache-Control", "no-store")
	return e.JSON(http.StatusOK, map[string]string{"site_key": config.SiteKey})
}

func (p *Platform) bindCaptcha(se *core.ServeEvent) {
	se.Router.Bind(&hook.Handler[*core.RequestEvent]{Id: "captcha", Func: requireCaptcha})
	newRoutes(se).GET("/api/auth/captcha", captchaInfo, publicAccess())
}
