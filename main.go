package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/plugins/migratecmd"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/spf13/cobra"

	"angelcloud/backend/api"
	_ "angelcloud/backend/internal/migrations"
	"angelcloud/backend/internal/platform"
)

// Limit slow headers and unused keep-alives separately from long uploads and downloads.
func configureHTTPServer(server *http.Server) {
	server.ReadHeaderTimeout = 10 * time.Second
	server.IdleTimeout = 90 * time.Second
}

func main() {
	app := pocketbase.New()

	var consoleDir, docsDir, grpcListen, grpcCert, grpcKey string
	app.RootCmd.PersistentFlags().StringVar(&consoleDir, "consoleDir", "",
		"directory with the built frontend, served at /app (empty disables it)")
	app.RootCmd.PersistentFlags().StringVar(&docsDir, "docsDir", "",
		"directory with the built user docs, for llms.txt and Markdown pages (default: docs beside consoleDir)")
	app.RootCmd.PersistentFlags().StringVar(&grpcListen, "grpcListen", platform.DefaultGRPCListen,
		"runner gRPC listen address (default "+platform.DefaultGRPCListen+"). Empty disables it. TLS is optional with grpcCert and grpcKey")
	app.RootCmd.PersistentFlags().StringVar(&grpcCert, "grpcCert", "", "TLS certificate for the runner gRPC listener")
	app.RootCmd.PersistentFlags().StringVar(&grpcKey, "grpcKey", "", "TLS private key for the runner gRPC listener")
	_ = app.RootCmd.ParseFlags(os.Args[1:])

	// Migrations are written by hand in internal/migrations; never generated from dashboard edits.
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangGo,
		Automigrate:  false,
		Dir:          "internal/migrations",
	})

	app.RootCmd.AddCommand(namespaceZFSKeyCommand(app), serviceStateCommand(app), provisionKproxyCommand(app))

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		configureHTTPServer(se.Server)
		return se.Next()
	})

	p := platform.Register(app)
	p.SetGRPC(platform.GRPCConfig{Listen: grpcListen, CertFile: grpcCert, KeyFile: grpcKey})

	if docsDir == "" {
		docsDir = defaultDocsDir(consoleDir)
	}

	if consoleDir != "" {
		app.OnServe().BindFunc(func(se *core.ServeEvent) error {
			// The console is a single-page app: unknown paths under /app fall back to index.html.
			// index.html is filled per request so the sample host uses the live services domain.
			// The public landing page is landing.html, at /.
			files := apis.Static(buildFS(consoleDir), false)
			se.Router.GET("/app/{path...}", func(e *core.RequestEvent) error {
				return serveConsoleOrFile(e, consoleDir, files)
			})
			se.Router.GET("/app", func(e *core.RequestEvent) error {
				return e.Redirect(http.StatusMovedPermanently, "/app/")
			})
			se.Router.GET("/{$}", func(e *core.RequestEvent) error {
				return serveRoot(e, consoleDir, docsDir)
			})
			bindAgentDocs(se.Router, consoleDir, docsDir)
			// Served from the console build at the site root, not under /app, so crawlers and
			// social previews can fetch them without following the disallowed /app/ tree.
			for _, name := range []string{"social-card.png", "favicon.svg", "favicon.ico", "favicon.png", "apple-touch-icon.png", "icon-512x512.png"} {
				rootFile := name
				se.Router.GET("/"+rootFile, func(e *core.RequestEvent) error {
					return serveConsoleStaticFile(e, consoleDir, rootFile)
				})
			}
			bindLegalPages(se.Router, consoleDir)
			bindAPIReference(se.Router, consoleDir)
			// Leave API and admin misses as PocketBase errors; website misses get HTML.
			se.Router.GET("/{path...}", func(e *core.RequestEvent) error {
				return serveWebsiteNotFound(e, consoleDir)
			})
			return se.Next()
		})
	}

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

func provisionKproxyCommand(app core.App) *cobra.Command {
	var storage, envFile, backendURL string
	command := &cobra.Command{Use: "edge-configure-kproxy <edge id>", Short: "Import Caddy TLS assets and provision a stateless kproxy edge", Args: cobra.ExactArgs(1), SilenceUsage: true, RunE: func(command *cobra.Command, args []string) error {
		count, err := platform.ProvisionKproxy(app, args[0], storage, envFile, backendURL)
		if err != nil {
			return err
		}
		command.Printf("Configured kproxy edge %s with %d imported certificates; credential written to protected env file.\n", args[0], count)
		return nil
	}}
	command.Flags().StringVar(&storage, "caddy-storage", "", "existing Caddy storage root")
	command.Flags().StringVar(&envFile, "env-file", "", "new credential environment file (must not exist)")
	command.Flags().StringVar(&backendURL, "backend-url", "http://127.0.0.1:7443", "edge gRPC URL")
	_ = command.MarkFlagRequired("caddy-storage")
	_ = command.MarkFlagRequired("env-file")
	return command
}

// namespaceZFSKeyCommand writes a namespace's raw ZFS key to a pipe, for zfs(8) to read when
// an operator moves existing datasets under its encryption roots. It never prints to a terminal.
func namespaceZFSKeyCommand(app core.App) *cobra.Command {
	return &cobra.Command{
		Use:          "namespace-zfs-key <namespace id>",
		Short:        "Write a namespace's raw ZFS key to a pipe",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, args []string) error {
			if info, err := os.Stdout.Stat(); err != nil || info.Mode()&os.ModeCharDevice != 0 {
				return errors.New("refusing to write a key to a terminal: pipe it to zfs")
			}
			key, err := platform.NamespaceZFSKey(app, args[0])
			if err != nil {
				return err
			}
			_, err = os.Stdout.Write(key)
			return err
		},
	}
}

// serviceStateCommand stops or starts a service for an operator, through the same hooks as
// the console. The running server's runners pick it up at their next heartbeat.
func serviceStateCommand(app core.App) *cobra.Command {
	return &cobra.Command{
		Use:          "service-state <service id> <running|stopped>",
		Short:        "Stop or start a service",
		Args:         cobra.ExactArgs(2),
		SilenceUsage: true,
		RunE: func(_ *cobra.Command, args []string) error {
			if args[1] != "running" && args[1] != "stopped" {
				return errors.New("the state must be running or stopped")
			}
			svc, err := app.FindRecordById("services", args[0])
			if err != nil {
				return err
			}
			svc.Set("desired_state", args[1])
			return app.Save(svc)
		},
	}
}

// serveLanding sends the public page. The sizes block is filled on each request from the
// public tier groups, so a change in the console shows up without a new frontend build.
func serveLanding(e *core.RequestEvent, consoleDir string) error {
	raw, err := fs.ReadFile(buildFS(consoleDir), "landing.html")
	if err != nil {
		return e.Redirect(http.StatusFound, "/app/")
	}
	page := fillDomain(string(raw), platform.DefaultServicesDomain(e.App))
	page, err = fillDemo(page, e.App)
	if err != nil {
		return err
	}
	const marker = "<!-- angel-sizes -->"
	const runtimesMarker = "<!-- angel-runtimes -->"
	sizes, showRuntimes := strings.Contains(page, marker), strings.Contains(page, runtimesMarker)
	if sizes || showRuntimes {
		models, err := platform.ListModels(e.App)
		if err != nil {
			return err
		}
		if showRuntimes {
			runtimes, err := platform.RenderRuntimes(models)
			if err != nil {
				return err
			}
			page = strings.Replace(page, runtimesMarker, runtimes, 1)
		}
		if sizes {
			disk, s3 := platform.StoragePrices(e.App)
			fragment, err := platform.RenderSizes(models, disk, s3, platform.ExportPrice(e.App))
			if err != nil {
				return err
			}
			page = strings.Replace(page, marker, fragment, 1)
		}
	}
	e.Response.Header().Set("Cache-Control", "no-cache")
	return e.HTML(http.StatusOK, page)
}

// fillDemo puts the landing demo between <!-- angel-demo --> and <!-- /angel-demo -->,
// replacing the illustration there. With no demo, the illustration stays.
func fillDemo(page string, app core.App) (string, error) {
	const open, end = "<!-- angel-demo -->", "<!-- /angel-demo -->"
	i := strings.Index(page, open)
	j := strings.Index(page, end)
	if i < 0 || j < i {
		return page, nil
	}
	demo, err := platform.RenderDemo(app)
	if err != nil {
		return "", err
	}
	if demo == "" {
		return page[:i] + page[i+len(open):j] + page[j+len(end):], nil
	}
	return page[:i] + demo + page[j+len(end):], nil
}

// serveConsoleOrFile serves built assets as files. The console document is index.html,
// filled on each request, including the SPA fallback for client routes.
func serveConsoleOrFile(e *core.RequestEvent, consoleDir string, files func(*core.RequestEvent) error) error {
	e.Response.Header().Set("X-Content-Type-Options", "nosniff")
	if strings.HasPrefix(e.Request.URL.Path, "/app/consent/") {
		e.Response.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		e.Response.Header().Set("Referrer-Policy", "no-referrer")
		e.Response.Header().Set("Cache-Control", "no-store")
	}
	if strings.HasSuffix(e.Request.URL.Path, "/index.html") {
		return e.Redirect(http.StatusMovedPermanently, strings.TrimSuffix(e.Request.URL.Path, "index.html"))
	}
	name := path.Clean(e.Request.PathValue("path"))
	if name != "." {
		if err := files(e); !errors.Is(err, router.ErrFileNotFound) {
			return err
		}
	}
	return serveConsole(e, consoleDir)
}

// serveConsole sends the console document. The sample host's domain comes from platform_config.
func serveConsole(e *core.RequestEvent, consoleDir string) error {
	raw, err := fs.ReadFile(buildFS(consoleDir), "index.html")
	if err != nil {
		return err
	}
	if e.Response.Header().Get("Cache-Control") == "" {
		e.Response.Header().Set("Cache-Control", "no-cache")
	}
	return e.HTML(http.StatusOK, fillDomain(string(raw), platform.DefaultServicesDomain(e.App)))
}

// fillDomain writes the services domain after the sample name my-app.angel.
// An unset domain leaves the name with no fake suffix.
func fillDomain(page, domain string) string {
	suffix := ""
	if domain != "" {
		suffix = "." + html.EscapeString(domain)
	}
	return strings.ReplaceAll(page, "<!-- angel-domain -->", suffix)
}

// serveConsoleStaticFile sends a file from the console build at a fixed site-root path.
func serveConsoleStaticFile(e *core.RequestEvent, consoleDir, name string) error {
	if name == "" || strings.Contains(name, "/") || name == "." || name == ".." {
		return serveWebsiteNotFound(e, consoleDir)
	}
	file, ok := openBuildFile(consoleDir, name)
	if !ok {
		return serveWebsiteNotFound(e, consoleDir)
	}
	return file.serve(e, "")
}

// legalPages are public pages served at /<name> from <name>.html in the console build.
var legalPages = []string{"privacy", "tos"}

// bindLegalPages serves each legal page at its canonical /<name>. Only the exact /<name>/
// redirects there; deeper paths stay website 404s.
func bindLegalPages(r *router.Router[*core.RequestEvent], consoleDir string) {
	for _, page := range legalPages {
		r.GET("/"+page, func(e *core.RequestEvent) error {
			return serveConsolePage(e, consoleDir, page+".html")
		})
		r.GET("/"+page+"/{$}", func(e *core.RequestEvent) error {
			return e.Redirect(http.StatusMovedPermanently, "/"+page)
		})
	}
}

func bindAPIReference(r *router.Router[*core.RequestEvent], consoleDir string) {
	// /api/ is the reference's address, like /docs/ and /app/.
	r.GET("/api/{$}", func(e *core.RequestEvent) error {
		return serveConsolePage(e, consoleDir, "api-reference/index.html")
	})
	r.GET("/api", func(e *core.RequestEvent) error {
		return e.Redirect(http.StatusMovedPermanently, "/api/")
	})
	// The backend owns the API contract, so it serves the spec it embeds. The API reference
	// page in the console build loads it from here.
	var tagOnce sync.Once
	var specETag string
	r.GET("/api/openapi.json", func(e *core.RequestEvent) error {
		raw, err := api.OpenAPIJSON()
		if err != nil {
			return e.InternalServerError("", err)
		}
		e.Response.Header().Set("Cache-Control", "no-cache")
		tagOnce.Do(func() { specETag = fmt.Sprintf(`W/"%x"`, sha256.Sum256(raw)) })
		e.Response.Header().Set("ETag", specETag)
		e.Response.Header().Set("Content-Type", "application/json")
		e.Response.Header().Set("X-Content-Type-Options", "nosniff")
		http.ServeContent(e.Response, e.Request, "openapi.json", time.Time{}, bytes.NewReader(raw))
		return nil
	})
}

// serveConsolePage sends a static page of the console build, or the website 404 when the
// build doesn't have it.
func serveConsolePage(e *core.RequestEvent, consoleDir, name string) error {
	raw, err := fs.ReadFile(buildFS(consoleDir), name)
	if err != nil {
		return serveWebsiteNotFound(e, consoleDir)
	}
	e.Response.Header().Set("Cache-Control", "no-cache")
	return e.HTML(http.StatusOK, string(raw))
}

// serveNotFound uses a separate built entry so public misses return an HTTP 404
// without needing console authentication or redirecting to the landing page.
func serveNotFound(e *core.RequestEvent, consoleDir string) error {
	raw, err := fs.ReadFile(buildFS(consoleDir), "404.html")
	if err != nil {
		return e.NotFoundError("", nil)
	}
	e.Response.Header().Set("Cache-Control", "no-cache")
	return e.HTML(http.StatusNotFound, string(raw))
}

func serveWebsiteNotFound(e *core.RequestEvent, consoleDir string) error {
	path := e.Request.URL.Path
	if path == "/api" || strings.HasPrefix(path, "/api/") || path == "/_" || strings.HasPrefix(path, "/_/") {
		return e.NotFoundError("", nil)
	}
	return serveNotFound(e, consoleDir)
}
