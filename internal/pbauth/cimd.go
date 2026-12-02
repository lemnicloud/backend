package pbauth

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

func (p *Provider) authorizeClient(e *core.RequestEvent, id, callback string) (*core.Record, error) {
	client, err := findClient(e.App, id)
	if err == nil {
		// A CIMD client may have added a callback since its document was last read.
		if client.GetString("source") == "cimd" && !matchingCallback(client, callback) {
			if u, ok := p.cimdURL(e.App, id); ok {
				p.refreshCIMD(e, client, u, callback)
			}
		}
		return client, nil
	}
	if !errors.Is(err, invalidClient) {
		return nil, err
	}
	u, ok := p.cimdURL(e.App, id)
	if !ok {
		return nil, invalidClient
	}
	// findClient also refuses a disabled client. Don't recreate it from its document.
	if _, err := e.App.FindFirstRecordByData(clientCollection, "client_id", id); !errors.Is(err, sql.ErrNoRows) {
		if err != nil {
			return nil, err
		}
		return nil, invalidClient
	}
	document, err := p.document(e, u, id, callback)
	if err != nil {
		return nil, err
	}
	err = e.App.RunInTransaction(func(tx core.App) error {
		var err error
		client, err = tx.FindFirstRecordByData(clientCollection, "client_id", id)
		if err == nil {
			if client.GetBool("disabled") {
				return invalidClient
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		client, err = newRecord(tx, clientCollection)
		if err != nil {
			return err
		}
		client.Set("client_id", id)
		client.Set("name", document.Name)
		client.Set("preset", "mcp")
		client.Set("source", "cimd")
		client.Set("redirect_uris", strings.Join(document.Callbacks, "\n"))
		client.Set("scopes", p.config.Scopes)
		client.Set("resources", []string{"mcp"})
		if err := tx.Save(client); err != nil {
			return invalidClient
		}
		return nil
	})
	return client, err
}

// cimdURL parses a client ID as a metadata document URL on an allowed host.
func (p *Provider) cimdURL(app core.App, id string) (*url.URL, bool) {
	if p.config.CIMDHosts == nil || len(id) > 512 {
		return nil, false
	}
	u, err := url.Parse(id)
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
		strings.Contains(id, "#") || u.EscapedPath() == "" || u.EscapedPath() == "/" || (u.Port() != "" && u.Port() != "443") ||
		slices.ContainsFunc(strings.Split(u.Path, "/"), func(part string) bool { return part == "." || part == ".." }) ||
		!slices.Contains(p.config.CIMDHosts(app), strings.ToLower(u.Hostname())) {
		return nil, false
	}
	return u, true
}

// document fetches and checks a client ID metadata document that must list callback.
func (p *Provider) document(e *core.RequestEvent, u *url.URL, id, callback string) (clientDocument, error) {
	document, err := p.fetch(e.Request.Context(), u)
	if err != nil || document.ID != id || strings.TrimSpace(document.Name) == "" || len(document.Name) > 100 ||
		!document.supportsPublicAuth() || len(document.Callbacks) == 0 ||
		(len(document.GrantTypes) > 0 && !slices.Contains(document.GrantTypes, "authorization_code")) ||
		!validCallback("mcp", callback) || !callbackListed("mcp", document.Callbacks, callback) {
		return clientDocument{}, invalidClient
	}
	return document, nil
}

// cimdRefreshInterval limits how often an unknown callback makes a CIMD client's document be
// fetched again.
const cimdRefreshInterval = time.Minute

// refreshCIMD fetches a CIMD client's document again when a request names a callback the
// stored record lacks, as when the client adds one. It updates the callbacks and name, and keeps
// the scopes, resources, and status superusers set. A failed fetch leaves the record as it was.
func (p *Provider) refreshCIMD(e *core.RequestEvent, client *core.Record, u *url.URL, callback string) {
	now := time.Now()
	if last, ok := p.refreshed.Load(client.Id); ok && now.Sub(last.(time.Time)) < cimdRefreshInterval {
		return
	}
	p.refreshed.Store(client.Id, now)
	document, err := p.document(e, u, client.GetString("client_id"), callback)
	if err != nil {
		return
	}
	client.Set("name", document.Name)
	client.Set("redirect_uris", strings.Join(document.Callbacks, "\n"))
	if err := e.App.Save(client); err != nil {
		e.App.Logger().Warn("Refreshing an OAuth client metadata document failed", "client", client.Id, "error", err)
		client.Load(client.Original().FieldsData())
	}
}

type clientDocument struct {
	ID          string          `json:"client_id"`
	Name        string          `json:"client_name"`
	Callbacks   []string        `json:"redirect_uris"`
	AuthMethod  string          `json:"token_endpoint_auth_method"`
	AuthMethods json.RawMessage `json:"token_endpoint_auth_methods_supported"`
	GrantTypes  []string        `json:"grant_types"`
}

func (d clientDocument) supportsPublicAuth() bool {
	if d.AuthMethods == nil {
		return d.AuthMethod == "" || d.AuthMethod == "none"
	}
	var methods []string
	return json.Unmarshal(d.AuthMethods, &methods) == nil && slices.Contains(methods, "none") &&
		(d.AuthMethod == "" || slices.Contains(methods, d.AuthMethod))
}

func fetchCIMD(ctx context.Context, u *url.URL) (clientDocument, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	host := u.Hostname()
	if _, err := netip.ParseAddr(host); err == nil {
		return clientDocument{}, invalidClient
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return clientDocument{}, invalidClient
	}
	for _, address := range addresses {
		ip := address.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || netip.MustParsePrefix("100.64.0.0/10").Contains(ip) ||
			netip.MustParsePrefix("192.0.0.0/24").Contains(ip) || netip.MustParsePrefix("198.18.0.0/15").Contains(ip) ||
			netip.MustParsePrefix("64:ff9b::/96").Contains(ip) || netip.MustParsePrefix("2002::/16").Contains(ip) {
			return clientDocument{}, invalidClient
		}
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, port, err := net.SplitHostPort(addr)
		if err != nil || target != host || port != "443" {
			return nil, invalidClient
		}
		var dialer net.Dialer
		for _, address := range addresses {
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(address.String(), port))
			if err == nil {
				return conn, nil
			}
		}
		return nil, invalidClient
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return clientDocument{}, err
	}
	req.Header.Set("Accept", "application/json")
	response, err := client.Do(req)
	if err != nil {
		return clientDocument{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return clientDocument{}, invalidClient
	}
	const maxDocument = 8192
	data, err := io.ReadAll(io.LimitReader(response.Body, maxDocument+1))
	if err != nil || len(data) > maxDocument {
		return clientDocument{}, invalidClient
	}
	var document clientDocument
	err = json.Unmarshal(data, &document)
	return document, err
}
