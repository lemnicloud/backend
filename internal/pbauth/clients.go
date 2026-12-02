package pbauth

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/url"
	"slices"
	"strings"

	"angelcloud/backend/internal/platformkey"

	"ganigeorgiev.com/pocketbase/dbx"
	validation "ganigeorgiev.com/pocketbase/ozzo-validation/v4"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

const clientCollection = "oauth_clients"

func randomValue() string {
	var value [32]byte
	_, _ = rand.Read(value[:])
	return base64.RawURLEncoding.EncodeToString(value[:])
}

func bindClients(app core.App) {
	// Save the visible field as an empty string. Only enrich authenticated
	// superuser responses with the decrypted value.
	app.OnRecordValidate(clientCollection).BindFunc(func(e *core.RecordEvent) error {
		if err := prepareClient(e.App, e.Record); err != nil {
			return err
		}
		return e.Next()
	})
	app.OnRecordUpdate(clientCollection).BindFunc(updateClientPolicy)
	app.OnRecordEnrich(clientCollection).BindFunc(func(e *core.RecordEnrichEvent) error {
		if err := e.Next(); err != nil {
			return err
		}
		e.Record.Hide("client_secret_sealed", "client_secret")
		if e.RequestInfo != nil && e.RequestInfo.HasSuperuserAuth() {
			value, err := clientSecret(e.App, e.Record)
			if err != nil {
				return errors.New("could not read OAuth client secret")
			}
			e.Record.Unhide("client_secret")
			e.Record.SetRaw("client_secret", value)
		}
		return nil
	})
	noStore := func(e *core.RecordRequestEvent) error {
		e.Response.Header().Set("Cache-Control", "no-store")
		return e.Next()
	}
	app.OnRecordViewRequest(clientCollection).BindFunc(noStore)
	app.OnRecordCreateRequest(clientCollection).BindFunc(func(e *core.RecordRequestEvent) error {
		e.Record.Set("source", "admin")
		return noStore(e)
	})
	app.OnRecordUpdateRequest(clientCollection).BindFunc(func(e *core.RecordRequestEvent) error {
		info, err := e.RequestInfo()
		if err != nil {
			return err
		}
		if value, submitted := info.Body["client_secret"]; submitted && value == "" && e.Record.GetString("preset") == "web" {
			e.Record.Set("client_secret", randomValue())
		}
		return noStore(e)
	})
	app.OnRecordsListRequest(clientCollection).BindFunc(func(e *core.RecordsListRequestEvent) error {
		e.Response.Header().Set("Cache-Control", "no-store")
		return e.Next()
	})
}

func updateClientPolicy(e *core.RecordEvent) error {
	client, previous := e.Record, e.Record.Original()
	callbacksChanged := client.GetString("redirect_uris") != previous.GetString("redirect_uris") ||
		client.GetString("preset") != previous.GetString("preset")
	scopes, resources := client.GetStringSlice("scopes"), client.GetStringSlice("resources")
	policyNarrowed := len(intersect(previous.GetStringSlice("scopes"), scopes)) < len(previous.GetStringSlice("scopes")) ||
		len(intersect(previous.GetStringSlice("resources"), resources)) < len(previous.GetStringSlice("resources"))
	if !callbacksChanged && !policyNarrowed {
		return e.Next()
	}
	return e.App.RunInTransaction(func(tx core.App) error {
		original := e.App
		e.App = tx
		defer func() { e.App = original }()
		if err := e.Next(); err != nil {
			return err
		}
		if callbacksChanged {
			requests, err := tx.FindAllRecords(requestCollection, dbx.HashExp{"client": client.Id, "redeemed": false})
			if err != nil {
				return err
			}
			for _, request := range requests {
				if !matchingCallback(client, request.GetString("redirect_uri")) {
					if err := tx.Delete(request); err != nil {
						return err
					}
				}
			}
		}
		if policyNarrowed {
			connections, err := tx.FindAllRecords(connectionCollection, dbx.HashExp{"client": client.Id, "revoked": false})
			if err != nil {
				return err
			}
			for _, connection := range connections {
				if err := narrowConnection(tx, connection, scopes, clientGrantValues(client, "resources")); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func narrowConnection(app core.App, connection *core.Record, scopes, resources []string) error {
	approvedScopes, err := readList(connection, "scopes")
	if err != nil {
		return err
	}
	approvedResources, err := readList(connection, "resources")
	if err != nil {
		return err
	}
	approvedScopes = intersect(approvedScopes, scopes)
	approvedResources = intersect(approvedResources, resources)
	connection.Set("scopes", approvedScopes)
	connection.Set("resources", approvedResources)
	connection.Set("revoked", len(approvedScopes) == 0 || len(approvedResources) == 0)
	return app.Save(connection)
}

func prepareClient(app core.App, record *core.Record) error {
	fieldError := func(field, message string) error {
		return validation.Errors{field: validation.NewError("invalid_oauth_client", message)}
	}
	if record.IsNew() && record.GetString("client_id") == "" {
		record.Set("client_id", randomValue())
	}
	original := record.Original()
	if !record.IsNew() && original.GetString("client_id") != record.GetString("client_id") {
		return fieldError("client_id", "The client ID cannot be changed.")
	}
	if id := record.GetString("client_id"); id == "" || strings.ContainsAny(id, " \t\r\n") {
		return fieldError("client_id", "Use a client ID without whitespace.")
	}
	if record.IsNew() && record.GetString("source") == "" {
		record.Set("source", "admin")
	} else if !record.IsNew() {
		record.Set("source", original.GetString("source"))
	}

	preset := record.GetString("preset")
	callbacks := strings.Fields(record.GetString("redirect_uris"))
	if len(callbacks) == 0 {
		return fieldError("redirect_uris", "Enter at least one callback URL.")
	}
	for _, callback := range callbacks {
		if !validCallback(preset, callback) {
			return fieldError("redirect_uris", "A callback URL does not match this client type.")
		}
	}
	record.Set("redirect_uris", strings.Join(callbacks, "\n"))
	scopes := record.GetStringSlice("scopes")
	if slices.ContainsFunc(scopes, func(scope string) bool { return scope != "openid" && scope != "profile" && scope != "email" }) &&
		len(record.GetStringSlice("resources")) == 0 {
		return fieldError("resources", "Choose a resource for API access scopes.")
	}
	secret := record.GetString("client_secret")
	oldSealed := original.GetString("client_secret_sealed")
	record.Set("client_secret_sealed", "")
	record.Set("client_secret", "")
	if preset != "web" {
		if secret != "" {
			return fieldError("client_secret", "Public clients use PKCE without a secret.")
		}
		return nil
	}
	if secret == "" {
		if oldSealed != "" {
			record.Set("client_secret_sealed", oldSealed)
			return nil
		}
		secret = randomValue()
	}
	if len(secret) < 32 || len(secret) > 512 {
		return fieldError("client_secret", "Use a secret between 32 and 512 characters.")
	}
	if oldSealed != "" {
		old, err := clientSecret(app, original)
		if err != nil {
			return err
		}
		if equalSecret(old, secret) {
			record.Set("client_secret_sealed", oldSealed)
			return nil
		}
	}
	aead, err := platformkey.AEAD(app.DataDir(), "angelcloud/oauth-client-secret/v1")
	if err != nil {
		return err
	}
	sealed, err := platformkey.Seal(aead, []byte(secret), []byte(record.GetString("client_id")))
	if err != nil {
		return err
	}
	record.Set("client_secret_sealed", sealed)
	return nil
}

func clientSecret(app core.App, client *core.Record) (string, error) {
	sealed := client.GetString("client_secret_sealed")
	if sealed == "" {
		return "", nil
	}
	aead, err := platformkey.AEAD(app.DataDir(), "angelcloud/oauth-client-secret/v1")
	if err != nil {
		return "", err
	}
	value, err := platformkey.Open(aead, sealed, []byte(client.GetString("client_id")))
	return string(value), err
}

func equalSecret(a, b string) bool {
	aHash, bHash := sha256.Sum256([]byte(a)), sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(aHash[:], bHash[:]) == 1
}

func validCallback(preset, raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 2048 || strings.Contains(raw, "#") || u.User != nil || u.Opaque != "" {
		return false
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil || q.Has("code") || q.Has("state") || q.Has("iss") || q.Has("error") || q.Has("error_description") {
		return false
	}
	switch preset {
	case "web":
		return u.Scheme == "https" && u.Hostname() != ""
	case "spa":
		return u.Scheme == "https" && u.Hostname() != "" ||
			u.Host == "" && strings.Contains(u.Scheme, ".") && strings.HasPrefix(u.Path, "/")
	case "native":
		return loopbackCallback(u)
	case "mcp":
		return u.Scheme == "https" && u.Hostname() != "" || loopbackCallback(u)
	default:
		return false
	}
}

// loopbackCallback reports a native app's loopback redirect. localhost counts too: RFC 8252
// discourages it, but MCP clients such as Claude Code register it.
func loopbackCallback(u *url.URL) bool {
	return u.Scheme == "http" && (u.Hostname() == "127.0.0.1" || u.Hostname() == "::1" || u.Hostname() == "localhost")
}

func matchingCallback(client *core.Record, raw string) bool {
	preset := client.GetString("preset")
	return validCallback(preset, raw) && callbackListed(preset, strings.Fields(client.GetString("redirect_uris")), raw)
}

// callbackListed reports whether raw is one of callbacks. A native or MCP client's loopback
// callback matches on any port, as RFC 8252 section 7.3 requires: the app picks a free port
// when it starts listening.
func callbackListed(preset string, callbacks []string, raw string) bool {
	if slices.Contains(callbacks, raw) {
		return true
	}
	if preset != "native" && preset != "mcp" {
		return false
	}
	want, _ := url.Parse(raw)
	if !loopbackCallback(want) {
		return false
	}
	for _, callback := range callbacks {
		registered, _ := url.Parse(callback)
		if loopbackCallback(registered) && registered.Hostname() == want.Hostname() &&
			registered.EscapedPath() == want.EscapedPath() && registered.RawQuery == want.RawQuery &&
			registered.ForceQuery == want.ForceQuery {
			return true
		}
	}
	return false
}
