package abcli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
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

func logoutCommand(origin string) *cobra.Command {
	return &cobra.Command{
		Use: "logout", Short: "Sign out and remove the saved login", GroupID: "cli",
		Args: terminalArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error { return logout(cmd, origin) },
	}
}

// serverMetadata is the authorization server metadata (RFC 8414) the CLI signs in with.
type serverMetadata struct {
	Issuer     string `json:"issuer"`
	Authorize  string `json:"authorization_endpoint"`
	Token      string `json:"token_endpoint"`
	Revocation string `json:"revocation_endpoint"`
}

// discover reads the server's metadata, so the issuer and endpoints come from the server
// rather than from ANGELBASE_URL.
func discover(ctx context.Context, origin string) (serverMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/.well-known/oauth-authorization-server", nil)
	if err != nil {
		return serverMetadata{}, err
	}
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return serverMetadata{}, fmt.Errorf("could not reach the angelbase API: %w", err)
	}
	defer res.Body.Close()
	var meta serverMetadata
	if res.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(res.Body, 1<<16)).Decode(&meta) != nil {
		return serverMetadata{}, errors.New("the server does not support signing in. Set ANGELBASE_API_KEY instead")
	}
	issuer, err := loginOrigin(meta.Issuer)
	if err != nil || issuer != meta.Issuer {
		return serverMetadata{}, errors.New("the server published an invalid issuer")
	}
	for _, endpoint := range []string{meta.Authorize, meta.Token, meta.Revocation} {
		if endpoint != "" && !strings.HasPrefix(endpoint, meta.Issuer+"/") {
			return serverMetadata{}, errors.New("the server published an endpoint outside its issuer")
		}
	}
	if meta.Authorize == "" || meta.Token == "" {
		return serverMetadata{}, errors.New("the server published incomplete sign-in metadata")
	}
	return meta, nil
}

func loginOrigin(raw string) (string, error) {
	client, err := NewClient(raw, "", "", nil)
	if err != nil {
		return "", err
	}
	return client.origin.Scheme + "://" + client.origin.Host, nil
}

func loginConfig(meta serverMetadata) oauth2.Config {
	return oauth2.Config{
		ClientID: "abcli",
		Endpoint: oauth2.Endpoint{AuthURL: meta.Authorize, TokenURL: meta.Token, AuthStyle: oauth2.AuthStyleInParams},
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
	meta, err := discover(cmd.Context(), origin)
	if err != nil {
		return err
	}
	cfg := loginConfig(meta)
	address, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer address.Close()
	cfg.RedirectURL = "http://" + address.Addr().String() + "/oauth/callback"
	state, verifier := oauth2.GenerateVerifier(), oauth2.GenerateVerifier()
	resource := oauth2.SetAuthURLParam("resource", meta.Issuer+"/api")
	signIn := cfg.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier), resource)

	type callback struct{ code, failure string }
	result := make(chan callback, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /oauth/callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != state || q.Get("iss") != meta.Issuer || len(q["state"]) != 1 || len(q["iss"]) != 1 {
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
	meta, err := discover(ctx, origin)
	if err != nil {
		return "", err
	}
	cfg := loginConfig(meta)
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

// logout revokes the saved login's refresh token, which ends its session on the server, and
// removes the file. The file is removed even if the server can't be reached.
func logout(cmd *cobra.Command, rawOrigin string) error {
	origin, err := loginOrigin(rawOrigin)
	if err != nil {
		return err
	}
	file, err := tokenFile(origin)
	if err != nil {
		return err
	}
	if _, err := os.Stat(file); errors.Is(err, os.ErrNotExist) {
		fmt.Fprintln(cmd.OutOrStdout(), "Not signed in.")
		return nil
	}
	lock, err := lockLogin(file + ".lock")
	if err != nil {
		return err
	}
	defer lock.Close()
	var token oauth2.Token
	if data, err := os.ReadFile(file); err == nil && json.Unmarshal(data, &token) == nil && token.RefreshToken != "" {
		if err := revoke(cmd.Context(), origin, token.RefreshToken); err != nil {
			fmt.Fprintln(cmd.ErrOrStderr(), "abcli: could not revoke the session on the server; it expires on its own:", err)
		}
	}
	if err := os.Remove(file); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	fmt.Fprintln(cmd.OutOrStdout(), "Signed out of Angelbase.")
	return nil
}

func revoke(ctx context.Context, origin, refreshToken string) error {
	meta, err := discover(ctx, origin)
	if err != nil {
		return err
	}
	if meta.Revocation == "" {
		return errors.New("the server publishes no revocation endpoint")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	form := url.Values{"token": {refreshToken}, "token_type_hint": {"refresh_token"}, "client_id": {"abcli"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, meta.Revocation, strings.NewReader(form.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", res.StatusCode)
	}
	return nil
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
