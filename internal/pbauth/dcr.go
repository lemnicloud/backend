package pbauth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

const (
	// maxDCRCallbacks bounds a registration's callbacks. Gemini sends six.
	maxDCRCallbacks = 10
	// dcrIdle is how long a registered client may go without an active connection before
	// cleanup deletes it.
	dcrIdle = 7 * 24 * time.Hour
)

type registrationRequest struct {
	Name          string   `json:"client_name"`
	Callbacks     []string `json:"redirect_uris"`
	AuthMethod    *string  `json:"token_endpoint_auth_method"`
	GrantTypes    []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
}

type registrationError struct{ code, description string }

func (err registrationError) Error() string { return err.description }

// RegisterClient implements dynamic client registration (RFC 7591). Anyone may register; the
// consent page warns about a client unless the request's callback is verified. A public client
// is an mcp-preset client; a confidential one is a web-preset client with a generated secret. A
// repeated registration returns the client it created before.
func (p *Provider) RegisterClient(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	if p.config.RegisterLimit != nil {
		if wait := p.config.RegisterLimit("address:" + e.RealIP()); wait != 0 {
			return rateLimited(e, wait)
		}
	}
	var fields map[string]json.RawMessage
	var request registrationRequest
	mediaType, _, _ := mime.ParseMediaType(e.Request.Header.Get("Content-Type"))
	d := json.NewDecoder(e.Request.Body)
	if mediaType != "application/json" || d.Decode(&fields) != nil || fields == nil {
		return p.refuseRegistration(e, nil, nil, registrationError{"invalid_client_metadata", "Send the client metadata as a JSON object."})
	}
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	slices.Sort(names)
	raw, _ := json.Marshal(fields)
	if err := json.Unmarshal(raw, &request); err != nil {
		return p.refuseRegistration(e, names, nil, registrationError{"invalid_client_metadata", "A client metadata field has the wrong type."})
	}
	hosts := callbackHosts(request.Callbacks)
	preset, method, err := checkRegistration(request)
	if err != nil {
		return p.refuseRegistration(e, names, hosts, err)
	}
	if p.config.RegisterLimit != nil {
		if wait := p.config.RegisterLimit("host:" + hosts[0]); wait != 0 {
			return rateLimited(e, wait)
		}
	}
	name := p.registeredName(e.App, request)
	callbacks := slices.Clone(request.Callbacks)
	slices.Sort(callbacks)
	callbacks = slices.Compact(callbacks)

	var client *core.Record
	reused := false
	err = e.App.RunInTransaction(func(tx core.App) error {
		existing, err := tx.FindFirstRecordByFilter(clientCollection, "source = 'dcr' && preset = {:preset} && name = {:name} && redirect_uris = {:callbacks}",
			dbx.Params{"preset": preset, "name": name, "callbacks": strings.Join(callbacks, "\n")})
		if err == nil {
			if existing.GetBool("disabled") {
				return registrationError{"invalid_client_metadata", "This client is disabled."}
			}
			client, reused = existing, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		client, err = newRecord(tx, clientCollection)
		if err != nil {
			return err
		}
		client.Set("client_id", "dcr-"+randomValue()[:32])
		client.Set("name", name)
		client.Set("preset", preset)
		client.Set("source", "dcr")
		client.Set("redirect_uris", strings.Join(callbacks, "\n"))
		client.Set("scopes", p.config.Scopes)
		client.Set("resources", []string{"mcp"})
		return tx.Save(client)
	})
	var refusal registrationError
	if errors.As(err, &refusal) {
		return p.refuseRegistration(e, names, hosts, refusal)
	}
	if err != nil {
		return oauthError(e, err)
	}
	response := map[string]any{
		"client_id": client.GetString("client_id"), "client_id_issued_at": client.GetDateTime("created").Time().Unix(),
		"client_name": client.GetString("name"), "redirect_uris": strings.Fields(client.GetString("redirect_uris")),
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"token_endpoint_auth_method": method, "scope": strings.Join(client.GetStringSlice("scopes"), " "),
	}
	if preset == "web" {
		secret, err := clientSecret(e.App, client)
		if err != nil || secret == "" {
			return oauthError(e, errors.New("could not read the client secret"))
		}
		response["client_secret"] = secret
		response["client_secret_expires_at"] = 0
	}
	e.App.Logger().Info("OAuth client registered", "name", name, "client", client.Id, "reused", reused,
		"auth_method", method, "grant_types", request.GrantTypes, "response_types", request.ResponseTypes,
		"callback_hosts", hosts, "fields", names)
	return e.JSON(http.StatusCreated, response)
}

// checkRegistration applies RFC 7591's rules to the fields this server reads. It returns the
// client's preset and the authentication method it gets.
func checkRegistration(request registrationRequest) (string, string, error) {
	if len(request.Callbacks) == 0 || len(request.Callbacks) > maxDCRCallbacks {
		return "", "", registrationError{"invalid_redirect_uri", "Send 1 to 10 redirect_uris."}
	}
	for _, grant := range request.GrantTypes {
		if grant != "authorization_code" && grant != "refresh_token" {
			return "", "", registrationError{"invalid_client_metadata", "Only the authorization_code and refresh_token grant types are supported."}
		}
	}
	if request.GrantTypes != nil && !slices.Contains(request.GrantTypes, "authorization_code") {
		return "", "", registrationError{"invalid_client_metadata", "grant_types must include authorization_code."}
	}
	if request.ResponseTypes != nil && (len(request.ResponseTypes) == 0 ||
		slices.ContainsFunc(request.ResponseTypes, func(kind string) bool { return kind != "code" })) {
		return "", "", registrationError{"invalid_client_metadata", "Only the code response type is supported."}
	}
	// RFC 7591 makes client_secret_basic the default.
	method := "client_secret_basic"
	if request.AuthMethod != nil {
		method = *request.AuthMethod
	}
	preset := ""
	switch method {
	case "none":
		preset = "mcp"
	case "client_secret_basic", "client_secret_post":
		preset = "web"
	default:
		return "", "", registrationError{"invalid_client_metadata", "token_endpoint_auth_method must be none, client_secret_basic, or client_secret_post."}
	}
	// A public client may also use a loopback callback; a confidential one only HTTPS.
	for _, callback := range request.Callbacks {
		if !validCallback(preset, callback) || strings.ContainsAny(callback, "\n\r\t ") {
			if preset == "mcp" {
				return "", "", registrationError{"invalid_redirect_uri", "Each redirect URI must be an HTTPS URL or a loopback address."}
			}
			return "", "", registrationError{"invalid_redirect_uri", "Each redirect URI must be an HTTPS URL."}
		}
	}
	return preset, method, nil
}

// registeredName is a verified entry's name when every callback matches that entry, and the
// client's own name otherwise. A missing name takes the first callback's host.
func (p *Provider) registeredName(app core.App, request registrationRequest) string {
	verified := ""
	for i, callback := range request.Callbacks {
		name, ok := p.verifiedName(app, callback)
		if !ok || (i > 0 && name != verified) {
			verified = ""
			break
		}
		verified = name
	}
	if verified != "" {
		return verified
	}
	name := strings.Join(strings.FieldsFunc(request.Name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
	if name == "" {
		if u, err := url.Parse(request.Callbacks[0]); err == nil && u.Hostname() != "" {
			name = u.Hostname()
		} else {
			name = "Unnamed app"
		}
	}
	if runes := []rune(name); len(runes) > 100 {
		name = string(runes[:100])
	}
	return name
}

// refuseRegistration answers a refused registration and logs which fields the client sent, so
// the shape of a new client's request can be read from the logs.
func (p *Provider) refuseRegistration(e *core.RequestEvent, names, hosts []string, err error) error {
	var refusal registrationError
	if !errors.As(err, &refusal) {
		return oauthError(e, err)
	}
	e.App.Logger().Info("OAuth client registration refused", "error", refusal.code, "reason", refusal.description,
		"callback_hosts", hosts, "fields", names)
	return e.JSON(http.StatusBadRequest, map[string]string{"error": refusal.code, "error_description": refusal.description})
}

// callbackHosts lists the callbacks' hosts, for logs: a callback's path can identify a user.
func callbackHosts(callbacks []string) []string {
	hosts := []string{}
	for _, callback := range callbacks[:min(len(callbacks), maxDCRCallbacks)] {
		if u, err := url.Parse(callback); err == nil && u.Host != "" && !slices.Contains(hosts, u.Host) {
			hosts = append(hosts, u.Host)
		}
	}
	return hosts
}

// cleanupRegisteredClients deletes clients registered over dcrIdle ago that have no active
// connection, with their pending requests.
func cleanupRegisteredClients(app core.App, now time.Time) error {
	clients, err := app.FindRecordsByFilter(clientCollection, "source = 'dcr' && created != '' && created <= {:past}", "created", 200, 0,
		dbx.Params{"past": now.Add(-dcrIdle).Format(types.DefaultDateLayout)})
	if err != nil {
		return err
	}
	for _, client := range clients {
		active, err := app.CountRecords(connectionCollection, dbx.HashExp{"client": client.Id, "revoked": false})
		if err != nil {
			return err
		}
		if active > 0 {
			continue
		}
		if err := app.Delete(client); err != nil {
			return err
		}
	}
	return nil
}
