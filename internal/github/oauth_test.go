package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestExchangeUserCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login/oauth/access_token" || r.Method != http.MethodPost {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("accept = %q", r.Header.Get("Accept"))
		}
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		for field, want := range map[string]string{
			"client_id": "id", "client_secret": "secret", "code": "code",
			"redirect_uri": "https://console.example/app/github/callback", "code_verifier": "verifier",
		} {
			if got := r.Form.Get(field); got != want {
				t.Errorf("%s = %q", field, got)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"access_token":"ghu_access","refresh_token":"ghr_refresh","expires_in":28800,"refresh_token_expires_in":15897600}`)
	}))
	defer server.Close()
	previous := WebBase
	WebBase = server.URL
	t.Cleanup(func() { WebBase = previous })

	tokens, err := ExchangeUserCode(context.Background(), "id", "secret", "code", "https://console.example/app/github/callback", "verifier")
	if err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken != "ghu_access" || tokens.RefreshToken != "ghr_refresh" {
		t.Fatalf("tokens = %+v", tokens)
	}
	if time.Until(tokens.AccessExpiresAt) < 7*time.Hour || time.Until(tokens.RefreshExpiresAt) < 180*24*time.Hour {
		t.Errorf("expiries = %v, %v", tokens.AccessExpiresAt, tokens.RefreshExpiresAt)
	}
}

func TestRefreshUserTokenBadRefresh(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/login/oauth/access_token" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"error":"bad_refresh_token","error_description":"The refresh token passed is incorrect or expired."}`)
	}))
	defer server.Close()
	previous := WebBase
	WebBase = server.URL
	t.Cleanup(func() { WebBase = previous })

	if _, err := RefreshUserToken(context.Background(), "id", "secret", "refresh"); !errors.Is(err, ErrBadRefreshToken) {
		t.Fatalf("err = %v", err)
	}
}

func TestUser(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer ghu_access" {
			t.Errorf("request = %s %s", r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":42,"login":"octocat","type":"User","avatar_url":"https://avatars.example/u/42"}`)
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	user, err := User(context.Background(), "ghu_access")
	if err != nil {
		t.Fatal(err)
	}
	if user.ID != 42 || user.Login != "octocat" || user.Type != "User" {
		t.Fatalf("user = %+v", user)
	}
}

func TestUserError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad credentials", http.StatusUnauthorized)
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	_, err := User(context.Background(), "bad")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("err = %v", err)
	}
}

func TestBranchesAndTags(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/branches":
			io.WriteString(w, `[{"name":"main"},{"name":"dev"}]`)
		case "/repos/acme/web/tags":
			io.WriteString(w, `[{"name":"v1.0.0"}]`)
		default:
			t.Errorf("path = %s", r.URL.Path)
		}
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	branches, truncated, err := Branches(context.Background(), "ghu_access", "acme/web")
	if err != nil || truncated || strings.Join(branches, ",") != "main,dev" {
		t.Fatalf("branches = %v, %v, %v", branches, truncated, err)
	}
	tags, truncated, err := Tags(context.Background(), "ghu_access", "acme/web")
	if err != nil || truncated || strings.Join(tags, ",") != "v1.0.0" {
		t.Fatalf("tags = %v, %v, %v", tags, truncated, err)
	}
}

func TestBranchAndTagExists(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/acme/web/branches/main":
			io.WriteString(w, `{"name":"main"}`)
		case "/repos/acme/web/git/ref/tags/v1.0.0":
			io.WriteString(w, `{"ref":"refs/tags/v1.0.0"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"message":"Not Found"}`)
		}
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	if exists, err := BranchExists(context.Background(), "ghu_access", "acme/web", "main"); err != nil || !exists {
		t.Fatalf("main exists = %v, %v", exists, err)
	}
	if exists, err := BranchExists(context.Background(), "ghu_access", "acme/web", "nope"); err != nil || exists {
		t.Fatalf("nope exists = %v, %v", exists, err)
	}
	if exists, err := TagExists(context.Background(), "ghu_access", "acme/web", "v1.0.0"); err != nil || !exists {
		t.Fatalf("v1.0.0 exists = %v, %v", exists, err)
	}
	if exists, err := TagExists(context.Background(), "ghu_access", "acme/web", "v9.9.9"); err != nil || exists {
		t.Fatalf("v9.9.9 exists = %v, %v", exists, err)
	}
}
