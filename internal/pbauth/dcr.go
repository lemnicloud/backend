package pbauth

import (
	"database/sql"
	"encoding/json"
	"errors"
	"mime"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/types"
)

// DCREntry lets clients register themselves for callbacks that start with one of its prefixes,
// or that equal one of its exact callbacks. The registered client takes the entry's name,
// whatever name the request gives.
type DCREntry struct {
	Name             string   `json:"name"`
	CallbackPrefixes []string `json:"callback_prefixes,omitempty"`
	// Callbacks are matched whole, for a client with one fixed callback, such as Grok's.
	Callbacks []string `json:"callbacks,omitempty"`
}

const (
	// maxDCRCallbacks bounds a registration's callbacks. Gemini sends six.
	maxDCRCallbacks = 10
	// dcrIdle is how long a registered client may go without an active connection before
	// cleanup deletes it.
	dcrIdle = 7 * 24 * time.Hour
)

// dcrSuffix is what may follow a prefix: an ID, with nothing that could leave the prefix's path
// once a browser normalizes the URL.
var dcrSuffix = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// dcrEntries returns the configured entries, skipping malformed ones.
func (p *Provider) dcrEntries(app core.App) []DCREntry {
	if p.config.DCRClients == nil {
		return nil
	}
	var entries []DCREntry
	for _, entry := range p.config.DCRClients(app) {
		name := strings.TrimSpace(entry.Name)
		if name == "" || len(name) > 100 || len(entry.CallbackPrefixes)+len(entry.Callbacks) == 0 ||
			slices.ContainsFunc(entry.CallbackPrefixes, func(prefix string) bool { return !validDCRPrefix(prefix) }) ||
			slices.ContainsFunc(entry.Callbacks, func(callback string) bool { return !validDCRPrefix(callback) }) {
			continue
		}
		entries = append(entries, DCREntry{Name: name, CallbackPrefixes: entry.CallbackPrefixes, Callbacks: entry.Callbacks})
	}
	return entries
}

// validDCRPrefix accepts an HTTPS URL with a host and a path, and nothing after the path. Exact
// callbacks follow the same rule.
func validDCRPrefix(prefix string) bool {
	u, err := url.Parse(prefix)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Opaque == "" &&
		strings.Trim(u.Path, "/") != "" && !strings.ContainsAny(prefix, "?#%\\") && !strings.Contains(u.Path, "/.")
}

// dcrEntryFor returns the entry that every callback matches.
func dcrEntryFor(entries []DCREntry, callbacks []string) (DCREntry, bool) {
	for _, entry := range entries {
		if !slices.ContainsFunc(callbacks, func(callback string) bool { return !entry.matches(callback) }) {
			return entry, true
		}
	}
	return DCREntry{}, false
}

func (entry DCREntry) matches(callback string) bool {
	if slices.Contains(entry.Callbacks, callback) {
		return true
	}
	for _, prefix := range entry.CallbackPrefixes {
		if rest, ok := strings.CutPrefix(callback, prefix); ok && dcrSuffix.MatchString(rest) {
			return true
		}
	}
	return false
}

type registrationRequest struct {
	Callbacks     []string `json:"redirect_uris"`
	AuthMethod    *string  `json:"token_endpoint_auth_method"`
	GrantTypes    []string `json:"grant_types"`
	ResponseTypes []string `json:"response_types"`
}

type registrationError struct{ code, description string }

func (err registrationError) Error() string { return err.description }

// RegisterClient implements dynamic client registration (RFC 7591) for callbacks that match an
// entry of the DCRClients setting. A public client is an mcp-preset client; a confidential one
// is a web-preset client with a generated secret. A repeated registration returns the client
// it created before.
func (p *Provider) RegisterClient(e *core.RequestEvent) error {
	e.Response.Header().Set("Cache-Control", "no-store")
	entries := p.dcrEntries(e.App)
	if len(entries) == 0 {
		return e.JSON(http.StatusNotFound, map[string]string{"error": "not_found"})
	}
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
	entry, ok := dcrEntryFor(entries, request.Callbacks)
	if !ok {
		// TEMPORARY: the full callbacks, to read Grok's exact callback. Remove after one attempt.
		e.App.Logger().Info("OAuth client registration callbacks", "callbacks", request.Callbacks)
		return p.refuseRegistration(e, names, hosts, registrationError{"invalid_redirect_uri", "This server accepts registrations only for the callbacks of the clients it allows."})
	}
	if p.config.RegisterLimit != nil {
		if wait := p.config.RegisterLimit("entry:" + entry.Name); wait != 0 {
			return rateLimited(e, wait)
		}
	}
	callbacks := slices.Clone(request.Callbacks)
	slices.Sort(callbacks)
	callbacks = slices.Compact(callbacks)

	var client *core.Record
	reused := false
	err = e.App.RunInTransaction(func(tx core.App) error {
		existing, err := tx.FindFirstRecordByFilter(clientCollection, "source = 'dcr' && preset = {:preset} && redirect_uris = {:callbacks}",
			dbx.Params{"preset": preset, "callbacks": strings.Join(callbacks, "\n")})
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
		client.Set("name", entry.Name)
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
	e.App.Logger().Info("OAuth client registered", "entry", entry.Name, "client", client.Id, "reused", reused,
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
	for _, callback := range request.Callbacks {
		if !validCallback("web", callback) {
			return "", "", registrationError{"invalid_redirect_uri", "Each redirect URI must be an HTTPS URL."}
		}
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
	switch method {
	case "none":
		return "mcp", method, nil
	case "client_secret_basic", "client_secret_post":
		return "web", method, nil
	}
	return "", "", registrationError{"invalid_client_metadata", "token_endpoint_auth_method must be none, client_secret_basic, or client_secret_post."}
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
