package abcli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestSavedLoginSerializesRefresh(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
