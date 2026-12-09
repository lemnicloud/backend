package platform

import (
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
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
