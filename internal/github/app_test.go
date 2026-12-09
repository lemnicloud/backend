package github

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func testKey(t *testing.T) (string, *rsa.PrivateKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	block := &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}
	return string(pem.EncodeToMemory(block)), key
}

func newTestApp(t *testing.T) (*App, *rsa.PrivateKey) {
	t.Helper()
	pemKey, key := testKey(t)
	app, err := NewApp(12345, pemKey)
	if err != nil {
		t.Fatal(err)
	}
	return app, key
}

func TestAppJWT(t *testing.T) {
	app, key := newTestApp(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	signed, err := app.JWT(now)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := jwt.Parse(signed, func(token *jwt.Token) (any, error) {
		if token.Method != jwt.SigningMethodRS256 {
			t.Fatalf("method = %v", token.Method)
		}
		return &key.PublicKey, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("parse = %v, %v", parsed, err)
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		t.Fatal("claims are not map claims")
	}
	if claims["iss"] != "12345" {
		t.Errorf("iss = %v", claims["iss"])
	}
	iat, err := claims.GetIssuedAt()
	if err != nil || !iat.Time.Equal(now.Add(-time.Minute)) {
		t.Errorf("iat = %v, %v", iat, err)
	}
	exp, err := claims.GetExpirationTime()
	if err != nil || !exp.Time.Equal(now.Add(9*time.Minute)) {
		t.Errorf("exp = %v, %v", exp, err)
	}
}

func TestMintInstallationToken(t *testing.T) {
	app, _ := newTestApp(t)
	expires := "2026-12-09T15:00:00Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app/installations/99/access_tokens" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			t.Error("missing bearer JWT")
		}
		if r.Header.Get("X-GitHub-Api-Version") != apiVersion {
			t.Errorf("api version = %q", r.Header.Get("X-GitHub-Api-Version"))
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("content type = %q", r.Header.Get("Content-Type"))
		}
		var body struct {
			RepositoryIDs []int64           `json:"repository_ids"`
			Permissions   map[string]string `json:"permissions"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.RepositoryIDs) != 1 || body.RepositoryIDs[0] != 456 {
			t.Errorf("repository_ids = %v", body.RepositoryIDs)
		}
		if body.Permissions["contents"] != "read" {
			t.Errorf("permissions = %v", body.Permissions)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"token":"ghs_test","expires_at":"`+expires+`"}`)
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	token, err := app.MintInstallationToken(context.Background(), 99, 456, map[string]string{"contents": "read"})
	if err != nil {
		t.Fatal(err)
	}
	if token.Value != "ghs_test" {
		t.Errorf("token = %q", token.Value)
	}
	want, _ := time.Parse(time.RFC3339, expires)
	if !token.ExpiresAt.Equal(want) {
		t.Errorf("expires = %v", token.ExpiresAt)
	}
}

func TestMintInstallationTokenError(t *testing.T) {
	app, _ := newTestApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "installation not found", http.StatusNotFound)
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	_, err := app.MintInstallationToken(context.Background(), 99, 456, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
}

func TestMintInstallationTokenRefusesRedirect(t *testing.T) {
	app, _ := newTestApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer server.Close()
	previous := APIBase
	APIBase = server.URL
	t.Cleanup(func() { APIBase = previous })

	if _, err := app.MintInstallationToken(context.Background(), 99, 456, nil); err == nil || !strings.Contains(err.Error(), "refusing a redirect") {
		t.Fatalf("err = %v", err)
	}
}

func TestNewAppRejectsInvalidKey(t *testing.T) {
	if _, err := NewApp(1, "not a key"); err == nil {
		t.Fatal("accepted an invalid private key")
	}
	if _, err := NewApp(0, "not a key"); err == nil {
		t.Fatal("accepted a missing app ID")
	}
}
