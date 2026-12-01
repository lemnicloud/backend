package abcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"angelcloud/backend/internal/apiformat"
)

const DefaultOrigin = "https://angelbase.ai.id"

type Client struct {
	origin    *url.URL
	key       string
	namespace string
	http      *http.Client
}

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
	if readOnly && method != http.MethodGet {
		return nil, errors.New("read-only commands can only send GET requests")
	}
	if c.key == "" {
		return nil, errors.New("set ANGELBASE_API_KEY to a namespace API key")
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

func (c *Client) namespaceID(ctx context.Context) (string, error) {
	if c.namespace != "" {
		return c.namespace, nil
	}
	res, err := c.request(ctx, http.MethodGet, "/api/collections/namespaces/records?perPage=1", "", "", nil, true)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	var page struct{ Items []struct{ ID string } }
	if err := json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&page); err != nil {
		return "", errors.New("could not read the API key's namespace")
	}
	if len(page.Items) != 1 || page.Items[0].ID == "" {
		return "", errors.New("the API key has no accessible namespace")
	}
	return page.Items[0].ID, nil
}
