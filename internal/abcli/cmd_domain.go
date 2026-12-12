package abcli

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
)

func init() {
	addNoun(noun{Name: "domain", Short: "Add custom domains to web services and pages", Group: "network"})
	addNoun(noun{Name: "route", Short: "Send a path of a web service to another service", Group: "network"})

	addCommand(&command{
		Noun: "domain", Verb: "list", Short: "List custom domains and their status",
		Args:     []arg{{Name: "service", Help: "Only this service's domains, or this page's with --page.", Optional: true}},
		Flags:    []flag{{Name: "page", Kind: kindBool, Help: "The name is a page, not a service."}},
		Examples: []string{"domain list", "domain list web", "domain list blog --page"},
		Run: func(x *ctx) error {
			q := url.Values{"perPage": {"500"}}
			ns, err := x.listNamespace()
			if err != nil {
				return err
			}
			if ns != "" {
				q.Set("namespace", ns)
			}
			if x.arg(0) != "" {
				kind := domainOwnerKind(x)
				id, err := x.resolve(kind, x.arg(0))
				if err != nil {
					return err
				}
				q.Set(kind, id)
			}
			q.Set("expand", "service,page")
			raw, err := x.get("/api/collections/domains/records", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"hostname", "service", "page", "status", "certificate_mode", "redirect_default", "last_error"}, Expand: map[string]string{"service": "name", "page": "name"}})
		},
	})
	addCommand(&command{
		Noun: "domain", Verb: "add", Short: "Add a custom domain and print the DNS record to create", Level: LevelWrite,
		Args:     []arg{{Name: "service", Help: "Service name, or page name with --page."}, {Name: "hostname", Help: "Domain, such as www.example.com."}},
		Flags:    []flag{{Name: "page", Kind: kindBool, Help: "Add it to a page instead of a service."}},
		Examples: []string{"domain add web www.example.com", "domain add blog docs.example.com --page"},
		Run: func(x *ctx) error {
			kind := domainOwnerKind(x)
			id, err := x.resolve(kind, x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.call(http.MethodPost, "/api/"+kind+"s/"+pathID(id)+"/domains", nil, map[string]any{"hostname": x.arg(1)})
			if err != nil {
				return err
			}
			x.note("Create the DNS record below, then run abcli domain check %s.", x.arg(1))
			return x.print(raw, view{})
		},
	})
	domainAction := func(verb, short, method, suffix string, level string, flags []flag, body func(*ctx) (map[string]any, error), done string, examples ...string) {
		addCommand(&command{
			Noun: "domain", Verb: verb, Short: short, Level: level,
			Args:     []arg{{Name: "hostname", Help: "The custom domain."}},
			Flags:    flags,
			Examples: examples,
			Run: func(x *ctx) error {
				base, err := x.domain(x.arg(0))
				if err != nil {
					return err
				}
				var b map[string]any
				if body != nil {
					if b, err = body(x); err != nil {
						return err
					}
				}
				if level == LevelDelete {
					if err := x.confirm("Remove " + x.arg(0) + "?"); err != nil {
						return err
					}
				}
				raw, err := x.call(method, base+suffix, nil, b)
				if err != nil {
					return err
				}
				d := ""
				if done != "" {
					d = done + " " + x.arg(0) + "."
				}
				return x.print(raw, view{Done: d})
			},
		})
	}
	domainAction("check", "Check a domain's DNS and certificate", http.MethodPost, "/check", LevelWrite, nil, nil, "", "domain check www.example.com")
	domainAction("remove", "Remove a custom domain", http.MethodDelete, "", LevelDelete, []flag{yesFlag}, nil, "Removed", "domain remove www.example.com --yes")
	domainAction("redirect", "Redirect the service's or page's default address to this domain", http.MethodPut, "/redirect", LevelWrite,
		[]flag{{Name: "off", Kind: kindBool, Help: "Stop redirecting."}},
		func(x *ctx) (map[string]any, error) { return map[string]any{"enabled": !x.on("off")}, nil },
		"Updated the redirect for", "domain redirect www.example.com", "domain redirect www.example.com --off")
	domainAction("verify", "Choose how a domain is verified", http.MethodPut, "/verification", LevelWrite,
		[]flag{{Name: "method", Kind: kindString, Help: "cname or txt. A root domain uses txt.", Required: true}},
		func(x *ctx) (map[string]any, error) {
			if x.str("method") == "" {
				return nil, usage("--method is required: cname or txt")
			}
			return map[string]any{"method": x.str("method")}, nil
		},
		"", "domain verify example.com --method txt")
	domainAction("cert-upload", "Use your own certificate for a domain", http.MethodPut, "/certificate", LevelWrite,
		[]flag{
			{Name: "cert-file", Kind: kindString, Help: "PEM certificate chain file (terminal only)."},
			{Name: "key-file", Kind: kindString, Help: "PEM private key file (terminal only)."},
			{Name: "cert", Kind: kindString, Help: "PEM certificate chain, inline."},
			{Name: "key", Kind: kindString, Help: "PEM private key, inline. It is stored encrypted."},
		},
		func(x *ctx) (map[string]any, error) {
			cert, key := x.str("cert"), x.str("key")
			if f := x.str("cert-file"); f != "" && !x.hosted {
				b, err := os.ReadFile(f)
				if err != nil {
					return nil, err
				}
				cert = string(b)
			}
			if f := x.str("key-file"); f != "" && !x.hosted {
				b, err := os.ReadFile(f)
				if err != nil {
					return nil, err
				}
				key = string(b)
			}
			if cert == "" || key == "" {
				return nil, usage("pass the certificate and key, with --cert-file and --key-file or --cert and --key")
			}
			return map[string]any{"certificate": cert, "private_key": key}, nil
		},
		"Uploaded a certificate for", "domain cert-upload www.example.com --cert-file cert.pem --key-file key.pem")
	domainAction("cert-remove", "Remove an uploaded certificate and go back to an automatic one", http.MethodDelete, "/certificate", LevelDelete,
		[]flag{yesFlag}, nil, "Removed the uploaded certificate of", "domain cert-remove www.example.com --yes")

	addCommand(&command{
		Noun: "route", Verb: "list", Short: "List a web service's path routes",
		Args:     []arg{serviceArg},
		Examples: []string{"route list web"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/service_routes/records", url.Values{"service": {id}, "perPage": {"500"}, "expand": {"target"}})
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"path", "exact", "target", "target_port", "strip_path"}, Expand: map[string]string{"target": "name"}})
		},
	})
	addCommand(&command{
		Noun: "route", Verb: "add", Short: "Send a path of a web service to a service", Level: LevelWrite,
		Args: []arg{serviceArg, {Name: "path", Help: "Path such as /api."}},
		Flags: []flag{
			{Name: "to", Kind: kindString, Help: "Service that serves the path.", Required: true},
			{Name: "port-slot", Kind: kindInt, Help: "Additional port slot (1 to 9) of this service to send it to, instead of the primary port."},
			{Name: "strip", Kind: kindBool, Help: "Remove the path before passing the request on."},
			{Name: "exact", Kind: kindBool, Help: "Match only this exact path, not paths under it."},
		},
		Examples: []string{"route add web /api --to api --strip", "route add web /admin --to web --port-slot 1"},
		Run: func(x *ctx) error {
			id, err := x.resolve("service", x.arg(0))
			if err != nil {
				return err
			}
			if x.str("to") == "" {
				return usage("--to is required")
			}
			target, err := x.resolve("service", x.str("to"))
			if err != nil {
				return err
			}
			body := map[string]any{"path": x.arg(1), "target": target}
			x.set(body, map[string]string{"port-slot": "target_port", "strip": "strip_path", "exact": "exact"})
			raw, err := x.call(http.MethodPost, "/api/services/"+pathID(id)+"/routes", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "route", Verb: "remove", Short: "Remove a path route", Level: LevelDelete,
		Args:     []arg{serviceArg, {Name: "path", Help: "The route's path."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"route remove web /api --yes"},
		Run: func(x *ctx) error {
			route, err := x.resolveRecord("route", x.arg(1), "service", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Remove the route " + x.arg(1) + " from " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/services/"+pathID(route["service"].(string))+"/routes/"+pathID(route["id"].(string)), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Removed " + x.arg(1) + "."})
		},
	})
}

// domain finds a custom domain's service and record ID by hostname.
// domain finds a custom domain by hostname and returns its endpoint, under the service or the
// page that owns it: /api/services/<id>/domains/<id> or /api/pages/<id>/domains/<id>.
func (x *ctx) domain(hostname string) (string, error) {
	id, err := x.resolve("domain", hostname)
	if err != nil {
		return "", err
	}
	raw, err := x.get("/api/collections/domains/records/"+pathID(id), url.Values{"fields": {"service,page"}})
	if err != nil {
		return "", err
	}
	var d struct{ Service, Page string }
	if err := json.Unmarshal(raw, &d); err != nil {
		return "", err
	}
	if d.Page != "" {
		return "/api/pages/" + pathID(d.Page) + "/domains/" + pathID(id), nil
	}
	return "/api/services/" + pathID(d.Service) + "/domains/" + pathID(id), nil
}

// domainOwnerKind is "page" with --page, else "service": the record kind a domain command's
// first argument names.
func domainOwnerKind(x *ctx) string {
	if x.on("page") {
		return "page"
	}
	return "service"
}
