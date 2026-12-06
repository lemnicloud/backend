package pbauth

import (
	"net/url"
	"regexp"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// VerifiedClient names callbacks the operator has checked belong to one app. Any client may
// register or publish a metadata document; the consent page calls it verified, under this
// name, only when the request's callback matches. A callback ending in "*" is a prefix that an
// ID follows. Any other callback matches whole, and a loopback one on any port.
type VerifiedClient struct {
	Name      string   `json:"name"`
	Callbacks []string `json:"callbacks"`
}

// callbackID is what may stand in for a "*": an ID, with nothing that could leave the prefix's
// path once a browser normalizes the URL.
var callbackID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// verifiedClients returns the configured entries, skipping malformed ones.
func (p *Provider) verifiedClients(app core.App) []VerifiedClient {
	if p.config.VerifiedClients == nil {
		return nil
	}
	var entries []VerifiedClient
	for _, entry := range p.config.VerifiedClients(app) {
		name := strings.TrimSpace(entry.Name)
		if name == "" || len(name) > 100 || len(entry.Callbacks) == 0 {
			continue
		}
		valid := true
		for _, callback := range entry.Callbacks {
			valid = valid && validVerifiedCallback(callback)
		}
		if valid {
			entries = append(entries, VerifiedClient{Name: name, Callbacks: entry.Callbacks})
		}
	}
	return entries
}

// validVerifiedCallback accepts an HTTPS prefix with a host and a path, ending in "*", or a
// whole callback an MCP client could register.
func validVerifiedCallback(callback string) bool {
	if prefix, ok := strings.CutSuffix(callback, "*"); ok {
		return validCallbackPrefix(prefix)
	}
	return !strings.Contains(callback, "*") && validCallback("mcp", callback)
}

// validCallbackPrefix accepts an HTTPS URL with a host and a path, and nothing after the path.
func validCallbackPrefix(prefix string) bool {
	u, err := url.Parse(prefix)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil && u.Opaque == "" &&
		strings.Trim(u.Path, "/") != "" && !strings.ContainsAny(prefix, "?#%\\*") && !strings.Contains(u.Path, "/.")
}

func verifiedCallback(pattern, callback string) bool {
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		rest, ok := strings.CutPrefix(callback, prefix)
		return ok && callbackID.MatchString(rest)
	}
	return callbackListed("mcp", []string{pattern}, callback)
}

// verifiedName is the name of the entry that callback matches, if one does.
func (p *Provider) verifiedName(app core.App, callback string) (string, bool) {
	for _, entry := range p.verifiedClients(app) {
		for _, pattern := range entry.Callbacks {
			if verifiedCallback(pattern, callback) {
				return entry.Name, true
			}
		}
	}
	return "", false
}

// consentClient is how the consent page names a client for one request. Clients a superuser
// created are verified. Others are verified when the request's callback matches an entry,
// and then take its name; otherwise the page shows their own name with a warning.
func (p *Provider) consentClient(app core.App, client *core.Record, callback string) map[string]any {
	host := ""
	if u, err := url.Parse(callback); err == nil {
		host = u.Hostname()
	}
	out := map[string]any{"client_name": client.GetString("name"), "verified": false, "redirect_host": host}
	switch client.GetString("source") {
	case "admin", "seed":
		out["verified"] = true
	default:
		if name, ok := p.verifiedName(app, callback); ok {
			out["client_name"], out["verified"] = name, true
		}
	}
	return out
}
