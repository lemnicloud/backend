package abcli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestSavedLoginSerializesRefresh(t *testing.T) {
	var calls atomic.Int32
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMetadata(w, r, server.URL) {
			return
		}
		calls.Add(1)
		if r.URL.Path != "/oauth/token" || r.FormValue("client_id") != "abcli" ||
			r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "initial-refresh" {
			http.Error(w, "wrong refresh request", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"access_token":"new-access","refresh_token":"new-refresh","expires_in":3600}`)
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "login.json")
	if err := saveLogin(file, &oauth2.Token{AccessToken: "expired", RefreshToken: "initial-refresh", Expiry: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		access string
		err    error
	}
	done := make(chan result, 2)
	for range 2 {
		go func() {
			access, err := savedCredential(t.Context(), server.URL, file)
			done <- result{access, err}
		}()
	}
	for range 2 {
		got := <-done
		if got.err != nil || got.access != "new-access" {
			t.Fatalf("saved login did not refresh: %v", got.err)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("refresh count = %d, want 1", n)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Fatalf("saved credentials have mode %o", info.Mode().Perm())
	}
}

// serveMetadata answers the authorization server metadata request, with endpoints under issuer.
func serveMetadata(w http.ResponseWriter, r *http.Request, issuer string) bool {
	if r.URL.Path != "/.well-known/oauth-authorization-server" {
		return false
	}
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprintf(w, `{"issuer":%q,"authorization_endpoint":%q,"token_endpoint":%q,"revocation_endpoint":%q}`,
		issuer, issuer+"/oauth/authorize", issuer+"/oauth/token", issuer+"/oauth/revoke")
	return true
}

func TestDiscoverRejectsForeignEndpoints(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"issuer":"http://127.0.0.1:1","authorization_endpoint":"https://evil.example/authorize","token_endpoint":"https://evil.example/token"}`)
	}))
	defer server.Close()
	if _, err := discover(t.Context(), server.URL); err == nil {
		t.Fatal("metadata with endpoints outside the issuer was accepted")
	}
}

func TestLogoutRevokesAndRemovesLogin(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("AppData", filepath.Join(home, "AppData"))
	var revoked atomic.Value
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serveMetadata(w, r, server.URL) {
			return
		}
		if r.URL.Path == "/oauth/revoke" && r.FormValue("client_id") == "abcli" {
			revoked.Store(r.FormValue("token"))
			return
		}
		http.Error(w, "unexpected request", 400)
	}))
	defer server.Close()
	file, err := tokenFile(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveLogin(file, &oauth2.Token{AccessToken: "access", RefreshToken: "saved-refresh"}); err != nil {
		t.Fatal(err)
	}
	command, err := NewTerminalCommand("test", server.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	command.SetArgs([]string{"logout"})
	command.SetOut(&out)
	if err := command.Execute(); err != nil || !strings.Contains(out.String(), "Signed out") {
		t.Fatalf("logout: %v %q", err, &out)
	}
	if revoked.Load() != "saved-refresh" {
		t.Fatal("logout did not revoke the refresh token")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("logout kept the saved login")
	}
}
