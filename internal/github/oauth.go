package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ErrBadRefreshToken is GitHub rejecting a refresh token. The connection has to be recreated.
var ErrBadRefreshToken = errors.New("github: the refresh token is no longer valid")

// OAuthError is a failed user authorization or refresh. Code is GitHub's error field.
type OAuthError struct {
	Code        string
	Description string
	StatusCode  int
}

func (e *OAuthError) Error() string {
	switch {
	case e.Code != "" && e.Description != "":
		return fmt.Sprintf("github oauth: %s: %s", e.Code, e.Description)
	case e.Code != "":
		return "github oauth: " + e.Code
	case e.StatusCode != 0:
		return fmt.Sprintf("github oauth: HTTP %d", e.StatusCode)
	default:
		return "github oauth: the authorization failed"
	}
}

// UserTokens is what GitHub returns for a user authorization or refresh.
type UserTokens struct {
	AccessToken      string
	RefreshToken     string
	AccessExpiresAt  time.Time
	RefreshExpiresAt time.Time
}

func tokenExpiry(seconds int64) time.Time {
	if seconds <= 0 {
		return time.Time{}
	}
	return time.Now().Add(time.Duration(seconds) * time.Second)
}

func exchangeToken(ctx context.Context, form url.Values) (UserTokens, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, WebBase+"/login/oauth/access_token", strings.NewReader(form.Encode()))
	if err != nil {
		return UserTokens{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := HTTP.Do(req)
	if err != nil {
		return UserTokens{}, fmt.Errorf("github: exchanging the authorization code: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return UserTokens{}, fmt.Errorf("github: reading the token response: %w", err)
	}
	if res.StatusCode != http.StatusOK {
		return UserTokens{}, &OAuthError{StatusCode: res.StatusCode}
	}
	var out struct {
		AccessToken           string `json:"access_token"`
		RefreshToken          string `json:"refresh_token"`
		ExpiresIn             int64  `json:"expires_in"`
		RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
		Error                 string `json:"error"`
		ErrorDescription      string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return UserTokens{}, fmt.Errorf("github: decoding the token response: %w", err)
	}
	if out.Error != "" {
		if out.Error == "bad_refresh_token" {
			return UserTokens{}, ErrBadRefreshToken
		}
		return UserTokens{}, &OAuthError{Code: out.Error, Description: out.ErrorDescription}
	}
	if out.AccessToken == "" {
		return UserTokens{}, errors.New("github: the token response has no access token")
	}
	return UserTokens{
		AccessToken:      out.AccessToken,
		RefreshToken:     out.RefreshToken,
		AccessExpiresAt:  tokenExpiry(out.ExpiresIn),
		RefreshExpiresAt: tokenExpiry(out.RefreshTokenExpiresIn),
	}, nil
}

// ExchangeUserCode turns the callback code into a user access token.
func ExchangeUserCode(ctx context.Context, clientID, clientSecret, code, redirectURL, verifier string) (UserTokens, error) {
	form := url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURL},
		"code_verifier": {verifier},
	}
	return exchangeToken(ctx, form)
}

// RefreshUserToken rotates the access and refresh tokens for a user authorization.
func RefreshUserToken(ctx context.Context, clientID, clientSecret, refreshToken string) (UserTokens, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"refresh_token": {refreshToken},
	}
	return exchangeToken(ctx, form)
}
