package abcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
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
	var apiError struct{ Message string }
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
		return "", errors.New("the API key reaches several namespaces. Choose one with --namespace or " + NamespaceEnv)
	}
}

// servicePageSize is how many services one lookup page reads. Tests shorten it.
var servicePageSize = 500

// recordID matches a PocketBase record ID: 15 lowercase letters and digits.
var recordID = regexp.MustCompile(`^[a-z0-9]{15}$`)

// serviceID resolves a service given by record ID or by name. A value shaped like a record
// ID is used as one, so a 15-character name without hyphens needs its ID. A name is looked
// up in the selected namespace, or in every namespace the key reaches when none is selected.
// API keys can't filter record lists, so this reads services' IDs and names a page at a time.
func (c *Client) serviceID(ctx context.Context, ref string) (string, error) {
	if recordID.MatchString(ref) {
		return ref, nil
	}
	query := url.Values{"fields": {"id,name"}, "perPage": {strconv.Itoa(servicePageSize)}, "skipTotal": {"1"}}
	if c.selected() {
		namespace, err := c.namespaceID(ctx)
		if err != nil {
			return "", err
		}
		query.Set("namespace", namespace)
	}
	var named []string
	for page := 1; ; page++ {
		query.Set("page", strconv.Itoa(page))
		res, err := c.request(ctx, http.MethodGet, "/api/collections/services/records?"+query.Encode(), "", "", nil, true)
		if err != nil {
			return "", err
		}
		var list struct{ Items []struct{ ID, Name string } }
		err = json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&list)
		res.Body.Close()
		if err != nil {
			return "", errors.New("could not look up the service")
		}
		for _, svc := range list.Items {
			if svc.ID == ref {
				return svc.ID, nil
			}
			if svc.Name == ref {
				named = append(named, svc.ID)
			}
		}
		if len(list.Items) < servicePageSize {
			break
		}
	}
	switch len(named) {
	case 1:
		return named[0], nil
	case 0:
		return "", fmt.Errorf("no service with the ID or name %q", ref)
	default:
		return "", fmt.Errorf("several namespaces have a service named %q. Choose one with --namespace or %s", ref, NamespaceEnv)
	}
}
