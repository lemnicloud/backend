package platform

import "ganigeorgiev.com/pocketbase/pocketbase/core"

// whoami says who the request is from, for abcli whoami: a user, a user's key (including an
// abcli or MCP login), or a namespace key, with its access level. It reads only.
func (p *Platform) whoami(e *core.RequestEvent) error {
	out := map[string]any{}
	switch {
	case isAPIKey(e.Auth):
		out["kind"] = "namespace key"
		out["key"] = e.Auth.GetString("name")
		out["level"] = e.Auth.GetString("level")
		if userID := e.Auth.GetString("user"); userID != "" {
			out["kind"] = "user key"
			if user, err := e.App.FindRecordById("users", userID); err == nil {
				out["handle"] = user.GetString("handle")
				out["email"] = user.GetString("email")
			}
		} else if ns, err := e.App.FindRecordById("namespaces", e.Auth.GetString("namespace")); err == nil {
			out["namespace"] = ns.GetString("slug")
		}
	case isUser(e.Auth):
		out["kind"] = "user"
		out["handle"] = e.Auth.GetString("handle")
		out["email"] = e.Auth.GetString("email")
	}
	return e.JSON(200, out)
}
