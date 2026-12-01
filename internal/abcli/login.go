package abcli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"golang.org/x/oauth2"
)

func loginCommand(origin string) *cobra.Command {
	return &cobra.Command{
		Use: "login", Short: "Sign in to Angelbase in your browser", GroupID: "cli",
		Args: terminalArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return browserLogin(cmd, origin) },
	}
}

func loginOrigin(raw string) (string, error) {
	client, err := NewClient(raw, "", "", nil)
	if err != nil {
		return "", err
	}
	return client.origin.Scheme + "://" + client.origin.Host, nil
}

func loginConfig(origin string) oauth2.Config {
	return oauth2.Config{
		ClientID: "abcli",
		Endpoint: oauth2.Endpoint{AuthURL: origin + "/oauth/authorize", TokenURL: origin + "/oauth/token", AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   []string{"namespaces:read", "namespaces:write", "namespaces:delete"},
	}
}

func browserLogin(cmd *cobra.Command, rawOrigin string) error {
	origin, err := loginOrigin(rawOrigin)
	if err != nil {
		return err
	}
	file, err := tokenFile(origin)
	if err != nil {
		return err
	}
	cfg := loginConfig(origin)
	address, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer address.Close()
	cfg.RedirectURL = "http://" + address.Addr().String() + "/oauth/callback"
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	resource := oauth2.SetAuthURLParam("resource", origin+"/api")
	signIn := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), resource)

	type callback struct{ code, failure string }
	result := make(chan callback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state || q.Get("iss") != origin || len(q["state"]) != 1 || len(q["iss"]) != 1 {
			http.Error(w, "Invalid sign-in response.", http.StatusBadRequest)
			return
		}
		reply := callback{code: q.Get("code"), failure: q.Get("error")}
		if reply.failure != "" || reply.code == "" || len(q["code"]) != 1 {
			reply = callback{failure: "Authorization was declined or failed."}
		}
		select {
		case result <- reply:
		default:
		}
		w.Header().Set("Cache-Control", "no-store")
		if reply.failure != "" {
			fmt.Fprintln(w, "Sign-in did not complete. Return to your terminal.")
			return
		}
		fmt.Fprintln(w, "Authorization received. Return to your terminal.")
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 3 * time.Second}
	defer server.Close()
	go func() { _ = server.Serve(address) }()
	fmt.Fprintf(cmd.OutOrStdout(), "Open this URL to sign in:\n%s\n", signIn)
	openBrowser(signIn)

	ctx, cancel := context.WithTimeout(cmd.Context(), 10*time.Minute)
	defer cancel()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case response := <-result:
		if response.failure != "" {
			return errors.New(response.failure)
		}
		exchange, stop := context.WithTimeout(ctx, 25*time.Second)
		defer stop()
		token, err := cfg.Exchange(exchange, response.code, oauth2.VerifierOption(verifier), resource)
		if err != nil {
			return errors.New("could not exchange the sign-in code")
		}
		if token.RefreshToken == "" {
			return errors.New("the server did not issue a refresh token")
		}
		if err := saveLogin(file, token); err != nil {
			return err
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Signed in to Angelbase.")
		return nil
	}
}

func openBrowser(url string) {
	var command *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		command = exec.Command("open", url)
	case "windows":
		command = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		command = exec.Command("xdg-open", url)
	}
	if command.Start() == nil {
		go func() { _ = command.Wait() }()
	}
}

func tokenFile(origin string) (string, error) {
	config, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(config, "abcli")
	hash := sha256.Sum256([]byte(origin))
	return filepath.Join(dir, "oauth-"+hex.EncodeToString(hash[:])+".json"), nil
}

func terminalCredential(ctx context.Context, rawOrigin, apiKey string) (string, error) {
	if strings.TrimSpace(apiKey) != "" {
		return apiKey, nil
	}
	origin, err := loginOrigin(rawOrigin)
	if err != nil {
		return "", err
	}
	file, err := tokenFile(origin)
	if err != nil {
		return "", err
	}
	return savedCredential(ctx, origin, file)
}

func savedCredential(ctx context.Context, origin, file string) (string, error) {
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	lock, err := lockLogin(file + ".lock")
	if err != nil {
		return "", err
	}
	defer lock.Close()
	data, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	var token oauth2.Token
	if json.Unmarshal(data, &token) != nil || token.RefreshToken == "" {
		return "", errors.New("invalid saved login. Run abcli login again")
	}
	if token.Valid() {
		return token.AccessToken, nil
	}
	cfg := loginConfig(origin)
	refresh, stop := context.WithTimeout(ctx, 25*time.Second)
	defer stop()
	next, err := cfg.TokenSource(refresh, &token).Token()
	if err != nil {
		return "", errors.New("could not refresh the Angelbase session. Run abcli login again")
	}
	if err := writeLogin(file, next); err != nil {
		return "", err
	}
	return next.AccessToken, nil
}

func saveLogin(file string, token *oauth2.Token) error {
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return err
	}
	lock, err := lockLogin(file + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	return writeLogin(file, token)
}

func writeLogin(file string, token *oauth2.Token) error {
	pending, err := os.CreateTemp(filepath.Dir(file), ".oauth-*")
	if err != nil {
		return err
	}
	defer os.Remove(pending.Name())
	err = json.NewEncoder(pending).Encode(token)
	if err == nil {
		err = pending.Sync()
	}
	closeErr := pending.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(pending.Name(), file)
}
