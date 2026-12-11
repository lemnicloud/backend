package abcli

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
)

func init() {
	addNoun(noun{Name: "volume", Short: "Give services persistent storage", Group: "storage"})
	addNoun(noun{Name: "snapshot", Short: "Snapshot volumes and restore them", Group: "storage"})
	addNoun(noun{Name: "backup", Short: "See and remove backup connections", Group: "storage"})
	addNoun(noun{Name: "network", Short: "Connect services on a private network", Group: "network"})

	volumeFlags := []flag{
		{Name: "service", Kind: kindString, Help: "Service to attach it to. Empty detaches it."},
		{Name: "mount", Kind: kindString, Help: "Where it mounts, under /srv, such as data. Filled in when the service's runtime requires a path."},
		{Name: "size", Kind: kindInt, Help: "Size in MB."},
		{Name: "s3", Kind: kindBool, Help: "Serve it over S3."},
		{Name: "public", Kind: kindBool, Help: "Allow anonymous S3 reads."},
	}
	volumeBody := func(x *ctx) (map[string]any, error) {
		body := map[string]any{}
		x.set(body, map[string]string{"mount": "mount_path", "size": "size_mb", "s3": "s3", "public": "public"})
		if x.changed("service") {
			body["service"] = ""
			if ref := x.str("service"); ref != "" {
				id, err := x.resolve("service", ref)
				if err != nil {
					return nil, err
				}
				body["service"] = id
			}
		}
		return body, nil
	}

	addCommand(&command{
		Noun: "volume", Verb: "list", Short: "List volumes",
		Examples: []string{"volume list"},
		Run: func(x *ctx) error {
			q := url.Values{"perPage": {"500"}, "expand": {"service"}}
			ns, err := x.listNamespace()
			if err != nil {
				return err
			}
			if ns != "" {
				q.Set("namespace", ns)
			}
			raw, err := x.get("/api/collections/volumes/records", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "region_name", "service", "mount_path", "size_mb", "used_bytes", "status", "s3"}, Expand: map[string]string{"service": "name"}})
		},
	})
	addCommand(&command{
		Noun: "volume", Verb: "show", Short: "Show a volume",
		Args:     []arg{{Name: "volume", Help: "Volume name."}},
		Examples: []string{"volume show data"},
		Run: func(x *ctx) error {
			id, err := x.resolve("volume", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/volumes/records/"+pathID(id), url.Values{"expand": {"service"}})
			if err != nil {
				return err
			}
			return x.print(raw, view{Expand: map[string]string{"service": "name"}})
		},
	})
	addCommand(&command{
		Noun: "volume", Verb: "create", Short: "Create a volume", Level: LevelWrite,
		Long: "Create a volume, attached to a service at a mount path under /srv, in the service's region. A service with a volume runs one cell. " +
			"Without --service, the volume is created in --region, which defaults to the only region when there is one.",
		Args:     []arg{{Name: "name", Help: "Volume name."}},
		Flags:    append([]flag{{Name: "region", Kind: kindString, Help: "Region for a volume without --service, such as sgp1. abcli region list shows them."}}, volumeFlags...),
		Examples: []string{"volume create data --service db --mount data --size 1024", "volume create files --region sgp1 --size 1024"},
		Run: func(x *ctx) error {
			body, err := volumeBody(x)
			if err != nil {
				return err
			}
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			body["name"], body["namespace"] = x.arg(0), ns
			if service, _ := body["service"].(string); service != "" && body["mount_path"] == nil {
				if fixed := x.requiredMountPath(service); fixed != "" {
					body["mount_path"] = fixed
				}
			}
			if service, _ := body["service"].(string); service != "" {
				if x.changed("region") {
					return usage("a volume for a service is in the service's region; leave out --region")
				}
				pool, err := x.servicePool(service)
				if err != nil {
					return err
				}
				body["pool"] = pool
			} else {
				pool, err := x.regionPool(x.str("region"))
				if err != nil {
					return err
				}
				body["pool"] = pool
			}
			raw, err := x.call(http.MethodPost, "/api/collections/volumes/records", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "volume", Verb: "update", Short: "Resize, move, or change a volume", Level: LevelWrite,
		Args:     []arg{{Name: "volume", Help: "Volume name."}},
		Flags:    volumeFlags,
		Examples: []string{"volume update data --size 2048", "volume update data --service ''"},
		Run: func(x *ctx) error {
			id, err := x.resolve("volume", x.arg(0))
			if err != nil {
				return err
			}
			body, err := volumeBody(x)
			if err != nil {
				return err
			}
			if len(body) == 0 {
				return usage("nothing to change. abcli volume update --help lists the settings")
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/volumes/records/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "volume", Verb: "delete", Short: "Delete a volume and its data", Level: LevelDelete,
		Args:     []arg{{Name: "volume", Help: "Volume name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"volume delete data --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("volume", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Delete volume " + x.arg(0) + " and all its data?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/collections/volumes/records/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})

	addCommand(&command{
		Noun: "snapshot", Verb: "list", Short: "List a volume's snapshots",
		Args:     []arg{{Name: "volume", Help: "Volume name."}},
		Examples: []string{"snapshot list data"},
		Run: func(x *ctx) error {
			id, err := x.resolve("volume", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/volumes/"+pathID(id)+"/snapshots", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "status", "size_mb", "unique_bytes", "created"}})
		},
	})
	addCommand(&command{
		Noun: "snapshot", Verb: "create", Short: "Take a snapshot of a volume", Level: LevelWrite,
		Args:     []arg{{Name: "volume", Help: "Volume name."}, {Name: "name", Help: "Snapshot name, unique within the volume.", Optional: true}},
		Examples: []string{"snapshot create data before-upgrade"},
		Run: func(x *ctx) error {
			id, err := x.resolve("volume", x.arg(0))
			if err != nil {
				return err
			}
			body := map[string]any{}
			if x.arg(1) != "" {
				body["name"] = x.arg(1)
			}
			raw, err := x.call(http.MethodPost, "/api/volumes/"+pathID(id)+"/snapshots", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "snapshot", Verb: "restore", Short: "Restore a snapshot into a new volume", Level: LevelWrite,
		Args: []arg{{Name: "volume", Help: "Volume name."}, {Name: "snapshot", Help: "Snapshot name."}},
		Flags: []flag{
			{Name: "name", Kind: kindString, Help: "Name of the new volume.", Required: true},
			{Name: "size", Kind: kindInt, Help: "Size of the new volume in MB. Defaults to the volume's size."},
		},
		Examples: []string{"snapshot restore data before-upgrade --name data-restored"},
		Run: func(x *ctx) error {
			snap, err := x.resolveRecord("snapshot", x.arg(1), "volume", x.arg(0))
			if err != nil {
				return err
			}
			if x.str("name") == "" {
				return usage("--name is required: the new volume's name")
			}
			body := map[string]any{"name": x.str("name")}
			x.set(body, map[string]string{"size": "size_mb"})
			raw, err := x.call(http.MethodPost, "/api/volumes/"+pathID(snap["volume"].(string))+"/snapshots/"+pathID(snap["id"].(string))+"/restore", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "snapshot", Verb: "delete", Short: "Delete a snapshot", Level: LevelDelete,
		Args:     []arg{{Name: "volume", Help: "Volume name."}, {Name: "snapshot", Help: "Snapshot name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"snapshot delete data before-upgrade --yes"},
		Run: func(x *ctx) error {
			snap, err := x.resolveRecord("snapshot", x.arg(1), "volume", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Delete snapshot " + x.arg(1) + " of " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/volumes/"+pathID(snap["volume"].(string))+"/snapshots/"+pathID(snap["id"].(string)), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(1) + "."})
		},
	})

	addCommand(&command{
		Noun: "network", Verb: "list", Short: "List private networks",
		Examples: []string{"network list"},
		Run: func(x *ctx) error {
			q := url.Values{"perPage": {"500"}}
			ns, err := x.listNamespace()
			if err != nil {
				return err
			}
			if ns != "" {
				q.Set("namespace", ns)
			}
			raw, err := x.get("/api/collections/networks/records", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "region_name", "ip_range", "created"}})
		},
	})
	addCommand(&command{
		Noun: "network", Verb: "show", Short: "Show a private network",
		Args:     []arg{{Name: "network", Help: "Network name."}},
		Examples: []string{"network show backend"},
		Run: func(x *ctx) error {
			id, err := x.resolve("network", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/networks/records/"+pathID(id), nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "network", Verb: "create", Short: "Create a private network", Level: LevelWrite,
		Args: []arg{{Name: "name", Help: "Network name."}},
		Long: "Create a private network in a region. Only services in that region can join it, and its region can't change later.",
		Flags: []flag{
			{Name: "ip-range", Kind: kindString, Help: "IPv4 CIDR range. Chosen for you when left out."},
			{Name: "region", Kind: kindString, Help: "Region, such as sgp1. Defaults to the only region when there is one. abcli region list shows them."},
		},
		Examples: []string{"network create backend", "network create backend --region sgp1"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			region, err := x.region(x.str("region"))
			if err != nil {
				return err
			}
			body := map[string]any{"name": x.arg(0), "namespace": ns, "region": region.ID}
			x.set(body, map[string]string{"ip-range": "ip_range"})
			if body["ip_range"] == nil {
				free, err := x.freeNetworkRange(ns)
				if err != nil {
					return err
				}
				body["ip_range"] = free
			}
			raw, err := x.call(http.MethodPost, "/api/collections/networks/records", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "network", Verb: "delete", Short: "Delete a private network", Level: LevelDelete,
		Args:     []arg{{Name: "network", Help: "Network name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"network delete backend --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("network", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Delete network " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/collections/networks/records/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})
	addCommand(&command{
		Noun: "network", Verb: "services", Short: "List the services on a network and the private endpoint of each",
		Args: []arg{{Name: "network", Help: "Network name."}},
		Flags: []flag{
			{Name: "runtime", Kind: kindString, Help: "Only services on this runtime, such as mariadb."},
			{Name: "search", Kind: kindString, Help: "Only services whose name contains this."},
		},
		Examples: []string{"network services backend", "network services backend --runtime postgresql"},
		Intents:  []string{"internal hostname", "connection string", "database host", "private endpoint"},
		Run: func(x *ctx) error {
			id, err := x.resolve("network", x.arg(0))
			if err != nil {
				return err
			}
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			q := url.Values{"network": {id}}
			for _, f := range []string{"runtime", "search"} {
				if v := x.str(f); v != "" {
					q.Set(f, v)
				}
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/service-options", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "runtime", "endpoint", "state"}})
		},
	})

	addCommand(&command{
		Noun: "backup", Verb: "list", Short: "List backup connections",
		Examples: []string{"backup list"},
		Run: func(x *ctx) error {
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			raw, err := x.get("/api/namespaces/"+pathID(ns)+"/backup-connections", nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "provider", "created"}})
		},
	})
	addCommand(&command{
		Noun: "backup", Verb: "delete", Short: "Remove a backup connection", Level: LevelDelete,
		Args:     []arg{{Name: "connection", Help: "Connection name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"backup delete drive --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("backup", x.arg(0))
			if err != nil {
				return err
			}
			ns, err := x.namespace()
			if err != nil {
				return err
			}
			if err := x.confirm("Remove the backup connection " + x.arg(0) + "?"); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/namespaces/"+pathID(ns)+"/backup-connections/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Removed " + x.arg(0) + "."})
		},
	})
}

// requiredMountPath is the mount path the service's runtime requires, or "".
func (x *ctx) requiredMountPath(service string) string {
	raw, err := x.get("/api/collections/services/records/"+pathID(service), url.Values{"fields": {"runtime"}})
	if err != nil {
		return ""
	}
	var svc struct{ Runtime string }
	_ = json.Unmarshal(raw, &svc)
	raw, err = x.get("/api/platform/runtimes", url.Values{"runtime": {svc.Runtime}})
	if err != nil {
		return ""
	}
	var rt struct {
		RequiredMountPath string `json:"required_mount_path"`
	}
	_ = json.Unmarshal(raw, &rt)
	return rt.RequiredMountPath
}

// servicePool is the runner pool of a service's tier, which a volume for it must use.
func (x *ctx) servicePool(service string) (string, error) {
	raw, err := x.get("/api/collections/services/records/"+pathID(service), url.Values{"fields": {"tier"}})
	if err != nil {
		return "", err
	}
	var svc struct{ Tier string }
	_ = json.Unmarshal(raw, &svc)
	models, err := x.models()
	if err != nil {
		return "", err
	}
	for _, m := range models {
		for _, t := range m.Tiers {
			if t.ID == svc.Tier {
				return m.Pool, nil
			}
		}
	}
	return "", nil
}

// platformRegion is a region from /api/platform/regions.
type platformRegion struct {
	ID, Name    string
	DisplayName string `json:"display_name"`
	S3Domain    string `json:"s3_domain,omitempty"`
	PagesDomain string `json:"pages_domain,omitempty"`
}

// region finds a region by name or ID. Empty is the only region, when there is one.
func (x *ctx) region(ref string) (platformRegion, error) {
	raw, err := x.get("/api/platform/regions", nil)
	if err != nil {
		return platformRegion{}, err
	}
	var list struct{ Items []platformRegion }
	if err := json.Unmarshal(raw, &list); err != nil {
		return platformRegion{}, errors.New("could not read the platform's regions")
	}
	var names []string
	for _, r := range list.Items {
		if ref != "" && (strings.EqualFold(r.Name, ref) || r.ID == ref) {
			return r, nil
		}
		names = append(names, r.Name)
	}
	switch {
	case len(list.Items) == 0:
		return platformRegion{}, errors.New("no region has tiers on offer yet")
	case ref == "" && len(list.Items) == 1:
		return list.Items[0], nil
	case ref == "":
		return platformRegion{}, usage("--region is required. Regions: %s", strings.Join(names, ", "))
	}
	return platformRegion{}, usage("no region %q. Regions: %s", ref, strings.Join(names, ", "))
}

// regionPool is the runner pool a volume without a service goes in, in a region: the pool of the
// region's first tier group.
func (x *ctx) regionPool(ref string) (string, error) {
	region, err := x.region(ref)
	if err != nil {
		return "", err
	}
	models, err := x.models()
	if err != nil {
		return "", err
	}
	for _, m := range models {
		if m.Region.ID == region.ID {
			return m.Pool, nil
		}
	}
	return "", fmt.Errorf("region %s has no tiers on offer", region.Name)
}

// freeNetworkRange picks a 10.x.0.0/24 range that no network in the namespace overlaps.
func (x *ctx) freeNetworkRange(ns string) (string, error) {
	raw, err := x.get("/api/collections/networks/records", url.Values{"namespace": {ns}, "perPage": {"500"}, "fields": {"ip_range"}})
	if err != nil {
		return "", err
	}
	var page struct {
		Items []struct {
			IPRange string `json:"ip_range"`
		}
	}
	_ = json.Unmarshal(raw, &page)
	var taken []netip.Prefix
	for _, n := range page.Items {
		if p, err := netip.ParsePrefix(n.IPRange); err == nil {
			taken = append(taken, p)
		}
	}
	for second := 1; second < 255; second++ {
		candidate := netip.MustParsePrefix(fmt.Sprintf("10.%d.0.0/24", second))
		if !slices.ContainsFunc(taken, candidate.Overlaps) {
			return candidate.String(), nil
		}
	}
	return "", usage("no free 10.x.0.0/24 range; pass --ip-range")
}
