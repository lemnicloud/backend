// Package github talks to the GitHub App API. It has no PocketBase imports so the token and
// webhook rules can be tested against a fake server.
package github

import (
	"bytes"
	"context"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	// DefaultAPIBase is where installation tokens are minted.
	DefaultAPIBase = "https://api.github.com"
	// DefaultWebBase is where the App's install and OAuth pages are.
	DefaultWebBase = "https://github.com"

	apiVersion = "2022-11-28"
)

// APIBase and WebBase are variables so tests can point them at httptest servers.
var (
	APIBase = DefaultAPIBase
	WebBase = DefaultWebBase
)

// App is a GitHub App registration: its ID and private key. It mints installation tokens;
// listing installations and OAuth user tokens live with the control plane.
type App struct {
	appID int64
	key   *rsa.PrivateKey
	http  *http.Client
}

// Token is one installation access token and when GitHub says it expires.
type Token struct {
	Value     string
	ExpiresAt time.Time
}

// APIError is a non-success response from GitHub. StatusCode lets callers distinguish a
// missing or forbidden installation from a network failure.
type APIError struct {
	StatusCode int
	Message    string
}

func (e *APIError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("github: HTTP %d", e.StatusCode)
	}
	return fmt.Sprintf("github: HTTP %d: %s", e.StatusCode, e.Message)
}

// NewApp parses the PEM private key GitHub issues and returns a client for it.
func NewApp(appID int64, privateKeyPEM string) (*App, error) {
	if appID <= 0 {
		return nil, errors.New("github: the app ID is missing")
	}
	key, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return nil, fmt.Errorf("github: parsing the app private key: %w", err)
	}
	return &App{
		appID: appID,
		key:   key,
		http: &http.Client{
			Timeout: 5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("github: refusing a redirect")
			},
		},
	}, nil
}

// JWT returns the short-lived RS256 token that authenticates as the App itself.
func (a *App) JWT(now time.Time) (string, error) {
	claims := jwt.RegisteredClaims{
		Issuer:    strconv.FormatInt(a.appID, 10),
		IssuedAt:  jwt.NewNumericDate(now.Add(-time.Minute)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
	}
	return jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(a.key)
}

// MintInstallationToken creates a token limited to one repository. permissions is the
// installation token's permission map, such as {"contents": "read"}.
func (a *App) MintInstallationToken(ctx context.Context, installationID, repositoryID int64, permissions map[string]string) (Token, error) {
	if installationID <= 0 {
		return Token{}, errors.New("github: the installation ID is missing")
	}
	if repositoryID <= 0 {
		return Token{}, errors.New("github: the repository ID is missing")
	}
	signed, err := a.JWT(time.Now())
	if err != nil {
		return Token{}, err
	}
	body := map[string]any{"repository_ids": []int64{repositoryID}}
	if len(permissions) > 0 {
		body["permissions"] = permissions
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Token{}, err
	}
	url := APIBase + "/app/installations/" + strconv.FormatInt(installationID, 10) + "/access_tokens"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+signed)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	res, err := a.http.Do(req)
	if err != nil {
		return Token{}, fmt.Errorf("github: minting the installation token: %w", err)
	}
	defer res.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if readErr != nil {
		return Token{}, fmt.Errorf("github: reading the installation token response: %w", readErr)
	}
	if res.StatusCode != http.StatusCreated {
		return Token{}, &APIError{StatusCode: res.StatusCode, Message: strings.TrimSpace(string(raw))}
	}
	var out struct {
		Token     string `json:"token"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(raw, &out); err != nil || out.Token == "" {
		return Token{}, errors.New("github: the installation token response is invalid")
	}
	expires, err := time.Parse(time.RFC3339, out.ExpiresAt)
	if err != nil {
		return Token{}, fmt.Errorf("github: the installation token expiry is invalid: %w", err)
	}
	return Token{Value: out.Token, ExpiresAt: expires}, nil
}
