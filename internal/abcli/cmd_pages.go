package abcli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func init() {
	addNoun(noun{Name: "page", Short: "Publish static sites from volumes", Group: "storage"})

	pageFlags := []flag{
		{Name: "spa", Kind: kindBool, Help: "Serve index.html for extensionless paths that match no object."},
		{Name: "enabled", Kind: kindBool, Help: "Serve the page. Off answers 503."},
		{Name: "root", Kind: kindString, Help: "Folder in the volume to serve, such as /static. / serves the top level."},
	}
	pageBody := func(x *ctx) map[string]any {
		body := map[string]any{}
		x.set(body, map[string]string{"spa": "spa", "enabled": "enabled", "root": "root"})
		return body
	}

	addCommand(&command{
		Noun: "page", Verb: "list", Short: "List pages",
		Examples: []string{"page list"},
		Run: func(x *ctx) error {
			q := url.Values{"perPage": {"500"}}
			ns, err := x.listNamespace()
			if err != nil {
				return err
			}
			if ns != "" {
				q.Set("namespace", ns)
			}
			raw, err := x.get("/api/collections/pages/records", q)
			if err != nil {
				return err
			}
			return x.print(raw, view{Columns: []string{"name", "region_name", "volume_name", "status", "spa", "url"}})
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "show", Short: "Show a page and its upload command",
		Args:     []arg{{Name: "page", Help: "Page name."}},
		Examples: []string{"page show blog"},
		Run: func(x *ctx) error {
			id, err := x.resolve("page", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.get("/api/collections/pages/records/"+pathID(id), nil)
			if err != nil {
				return err
			}
			if err := x.print(raw, view{}); err != nil {
				return err
			}
			if x.format != FormatHuman {
				return nil
			}
			command, err := x.pageSyncCommand(raw)
			if err != nil {
				return err
			}
			if command != "" {
				_, err = fmt.Fprintln(x.out, "\n"+command)
			}
			return err
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "create", Short: "Create a page", Level: LevelWrite,
		Long: "Create a page in a region's pages domain, optionally serving a public volume. " +
			"Upload files with aws s3 sync; the page shows the command.",
		Args: []arg{{Name: "name", Help: "Page name, a DNS label."}},
		Flags: []flag{
			{Name: "region", Kind: kindString, Help: "Region, such as sgp1. abcli region list shows them."},
			{Name: "volume", Kind: kindString, Help: "Public volume to serve. Can be connected later."},
			{Name: "spa", Kind: kindBool, Help: "Serve index.html for extensionless paths that match no object."},
			{Name: "root", Kind: kindString, Help: "Folder in the volume to serve, such as /static. / serves the top level."},
		},
		Examples: []string{"page create blog --region sgp1", "page create blog --region sgp1 --volume blog-data --spa", "page create docs --region sgp1 --volume site --root /static"},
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
			if x.changed("volume") && x.str("volume") != "" {
				id, err := x.resolve("volume", x.str("volume"))
				if err != nil {
					return err
				}
				body["volume"] = id
			}
			x.set(body, map[string]string{"spa": "spa", "root": "root"})
			raw, err := x.call(http.MethodPost, "/api/collections/pages/records", nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "update", Short: "Change how a page serves", Level: LevelWrite,
		Args:     []arg{{Name: "page", Help: "Page name."}},
		Flags:    pageFlags,
		Examples: []string{"page update blog --spa=true", "page update blog --enabled=false"},
		Run: func(x *ctx) error {
			id, err := x.resolve("page", x.arg(0))
			if err != nil {
				return err
			}
			body := pageBody(x)
			if len(body) == 0 {
				return usage("nothing to change. abcli page update --help lists the settings")
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/pages/records/"+pathID(id), nil, body)
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "connect", Short: "Serve a volume from a page", Level: LevelWrite,
		Args:     []arg{{Name: "page", Help: "Page name."}},
		Flags:    []flag{{Name: "volume", Kind: kindString, Help: "Public S3 volume in the page's region. Pages may share one, each with its own --root."}},
		Examples: []string{"page connect blog --volume blog-data"},
		Run: func(x *ctx) error {
			if !x.changed("volume") || x.str("volume") == "" {
				return usage("--volume is required")
			}
			id, err := x.resolve("page", x.arg(0))
			if err != nil {
				return err
			}
			volume, err := x.resolve("volume", x.str("volume"))
			if err != nil {
				return err
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/pages/records/"+pathID(id), nil, map[string]any{"volume": volume})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "disconnect", Short: "Stop serving a volume from a page", Level: LevelWrite,
		Args:     []arg{{Name: "page", Help: "Page name."}},
		Examples: []string{"page disconnect blog"},
		Run: func(x *ctx) error {
			id, err := x.resolve("page", x.arg(0))
			if err != nil {
				return err
			}
			raw, err := x.call(http.MethodPatch, "/api/collections/pages/records/"+pathID(id), nil, map[string]any{"volume": ""})
			if err != nil {
				return err
			}
			return x.print(raw, view{})
		},
	})
	addCommand(&command{
		Noun: "page", Verb: "delete", Short: "Delete a page", Level: LevelDelete,
		Args:     []arg{{Name: "page", Help: "Page name."}},
		Flags:    []flag{yesFlag},
		Examples: []string{"page delete blog --yes"},
		Run: func(x *ctx) error {
			id, err := x.resolve("page", x.arg(0))
			if err != nil {
				return err
			}
			if err := x.confirm("Delete page " + x.arg(0) + "? The volume and its public S3 access stay."); err != nil {
				return err
			}
			raw, err := x.call(http.MethodDelete, "/api/collections/pages/records/"+pathID(id), nil, nil)
			if err != nil {
				return err
			}
			return x.print(raw, view{Done: "Deleted " + x.arg(0) + "."})
		},
	})
}

// pageSyncCommand builds the aws s3 sync command for a page's volume, or "" when the page
// has no volume or its region has no S3 domain.
func (x *ctx) pageSyncCommand(raw []byte) (string, error) {
	var page struct {
		Namespace  string `json:"namespace"`
		Region     string `json:"region"`
		VolumeName string `json:"volume_name"`
		Root       string `json:"root"`
	}
	if err := json.Unmarshal(raw, &page); err != nil || page.VolumeName == "" {
		return "", nil
	}
	raw, err := x.get("/api/collections/namespaces/records/"+pathID(page.Namespace), url.Values{"fields": {"slug"}})
	if err != nil {
		return "", err
	}
	var ns struct{ Slug string }
	_ = json.Unmarshal(raw, &ns)
	region, err := x.region(page.Region)
	if err != nil || ns.Slug == "" || region.S3Domain == "" {
		return "", nil
	}
	// The page serves its root folder, so the build goes there: s3://<volume>/static.
	target := page.VolumeName
	if folder := strings.Trim(page.Root, "/"); folder != "" {
		target += "/" + folder
	}
	return fmt.Sprintf("aws s3 sync ./dist s3://%s --endpoint-url https://%s.%s", target, ns.Slug, region.S3Domain), nil
}
