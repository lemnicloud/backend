package abcli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"angelcloud/backend/internal/apiformat"
)

const DefaultOrigin = "https://angelbase.ai.id"

// NamespaceEnv selects the namespace for commands, like --namespace.
const NamespaceEnv = "ANGELBASE_NAMESPACE"

type Client struct {
	origin *url.URL
	key    string
	// namespace is the resolved namespace ID. selection is a slug or ID still to resolve.
	namespace string
	selection string
	http      *http.Client
	// forwardedProto and forwardedHost are the public origin a hosted caller was reached at,
	// sent so the API can show public URLs (such as a webhook's) instead of the loopback one.
	forwardedProto string
	forwardedHost  string
}

// WithForwardedOrigin makes requests carry X-Forwarded-Proto and X-Forwarded-Host.
func (c *Client) WithForwardedOrigin(scheme, host string) *Client {
	c.forwardedProto, c.forwardedHost = scheme, host
	return c
}

// NewClient makes an API client. namespace is a namespace ID the caller already knows, such
// as a namespace key's own; use WithNamespace for a slug or ID chosen by the user.
func NewClient(origin, key, namespace string, transport *http.Client) (*Client, error) {
	if origin == "" {
		origin = DefaultOrigin
	}
	u, err := url.Parse(origin)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Path != "" && u.Path != "/") ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return nil, errors.New("ANGELBASE_URL must be an HTTPS origin or a loopback HTTP origin")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || host == "127.0.0.1" || host == "::1")) {
		return nil, errors.New("ANGELBASE_URL must be an HTTPS origin or a loopback HTTP origin")
	}
	if transport == nil {
		transport = &http.Client{Timeout: 45 * time.Second}
	}
	httpClient := *transport
	httpClient.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &Client{origin: u, key: strings.TrimSpace(key), namespace: namespace, http: &httpClient}, nil
}

func (c *Client) request(ctx context.Context, method, path, contentType, accept string, body io.Reader, readOnly bool) (*http.Response, error) {
	if readOnly && method != http.MethodGet && method != http.MethodPost {
		return nil, errors.New("read-only commands can only send GET or POST requests")
	}
	if c.key == "" {
		return nil, errors.New("set ANGELBASE_API_KEY to an API key")
	}
	if !strings.HasPrefix(path, "/api/") {
		return nil, errors.New("invalid API path")
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin.Scheme+"://"+c.origin.Host+path, body)
	if err != nil {
		return nil, errors.New("could not prepare the API request")
	}
	req.Header.Set("Authorization", "Bearer "+c.key)
	if c.forwardedHost != "" {
		req.Header.Set("X-Forwarded-Host", c.forwardedHost)
		req.Header.Set("X-Forwarded-Proto", c.forwardedProto)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach the angelbase API: %w", err)
	}
	if res.StatusCode >= 200 && res.StatusCode < 300 {
		return res, nil
	}
	defer res.Body.Close()
	// Errors are read as JSON whatever format was asked for, so the CLI can explain them.
	var apiError struct {
		Message string
		Data    map[string]json.RawMessage
	}
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8192))
	if format, ok := apiformat.FromMediaType(res.Header.Get("Content-Type")); ok {
		if converted, err := apiformat.Decode(raw, format); err == nil {
			raw = converted
		}
	}
	_ = json.Unmarshal(raw, &apiError)
	if apiError.Message == "" {
		apiError.Message = http.StatusText(res.StatusCode)
	}
	// PocketBase puts each invalid field's message in data.
	var fields []string
	for field, raw := range apiError.Data {
		var detail struct{ Message string }
		if json.Unmarshal(raw, &detail) == nil && detail.Message != "" {
			fields = append(fields, field+": "+detail.Message)
		}
	}
	if len(fields) != 0 {
		sort.Strings(fields)
		apiError.Message = strings.TrimSuffix(apiError.Message, ".") + ". " + strings.Join(fields, "; ")
	}
	return nil, fmt.Errorf("HTTP %d: %s", res.StatusCode, apiError.Message)
}

// WithNamespace returns a copy of the client that acts in the namespace with this slug or
// ID. An empty selection keeps the client's namespace.
func (c *Client) WithNamespace(selection string) *Client {
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return c
	}
	copied := *c
	copied.namespace, copied.selection = "", selection
	return &copied
}

// selected reports whether the user chose a namespace, so lists should show only it.
func (c *Client) selected() bool { return c.namespace != "" || c.selection != "" }

// errSeveralNamespaces means no namespace was chosen and the key reaches more than one.
var errSeveralNamespaces = errors.New("the API key reaches several namespaces. Choose one with --namespace or " + NamespaceEnv)

// namespaceID is the namespace commands act in: the one selected, or the key's only one.
func (c *Client) namespaceID(ctx context.Context) (string, error) {
	if c.namespace != "" {
		return c.namespace, nil
	}
	perPage := "2"
	if c.selection != "" {
		perPage = "1000"
	}
	res, err := c.request(ctx, http.MethodGet, "/api/collections/namespaces/records?fields=id,slug&perPage="+perPage, "", "", nil, true)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var page struct{ Items []struct{ ID, Slug string } }
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&page); err != nil {
		return "", errors.New("could not read the API key's namespaces")
	}
	switch {
	case c.selection != "":
		for _, ns := range page.Items {
			if ns.ID == c.selection || ns.Slug == c.selection {
				c.namespace = ns.ID
				return ns.ID, nil
			}
		}
		return "", fmt.Errorf("the API key does not reach namespace %q", c.selection)
	case len(page.Items) == 1 && page.Items[0].ID != "":
		c.namespace = page.Items[0].ID
		return c.namespace, nil
	case len(page.Items) == 0:
		return "", errors.New("the API key has no accessible namespace")
	default:
		return "", errSeveralNamespaces
	}
}

// call sends one JSON request and returns the JSON response body.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body any) ([]byte, error) {
	if len(query) != 0 {
		path += "?" + query.Encode()
	}
	var reader io.Reader
	contentType := ""
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader, contentType = bytes.NewReader(raw), "application/json"
	}
	res, err := c.request(ctx, method, path, contentType, "application/json", reader, false)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	return io.ReadAll(io.LimitReader(res.Body, maxResponse))
}

// callTimeout is call with its own time limit, for a request that waits on work longer than
// the client's usual 45 seconds, such as service exec.
func (c *Client) callTimeout(ctx context.Context, method, path string, body any, timeout time.Duration) ([]byte, error) {
	long := *c
	httpClient := *c.http
	httpClient.Timeout = timeout
	long.http = &httpClient
	return long.call(ctx, method, path, nil, body)
}

// maxResponse caps one API response.
const maxResponse = 32 << 20
