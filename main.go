package main

import (
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/pocketbase/pocketbase"
	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
	"github.com/pocketbase/pocketbase/plugins/migratecmd"

	_ "angelcloud/backend/internal/migrations"
	"angelcloud/backend/internal/platform"
)

func main() {
	app := pocketbase.New()

	var consoleDir string
	app.RootCmd.PersistentFlags().StringVar(&consoleDir, "consoleDir", "",
		"directory with the built frontend, served at /app (empty disables it)")
	_ = app.RootCmd.ParseFlags(os.Args[1:])

	// Migrations are written by hand in internal/migrations; never generated from dashboard edits.
	migratecmd.MustRegister(app, app.RootCmd, migratecmd.Config{
		TemplateLang: migratecmd.TemplateLangGo,
		Automigrate:  false,
		Dir:          "internal/migrations",
	})

	platform.Register(app)

	if consoleDir != "" {
		app.OnServe().BindFunc(func(se *core.ServeEvent) error {
			// The console is a single-page app: unknown paths under /app fall back to index.html.
			// The public landing page is landing.html, at /.
			se.Router.GET("/app/{path...}", apis.Static(os.DirFS(consoleDir), true))
			se.Router.GET("/app", func(e *core.RequestEvent) error { return e.Redirect(http.StatusFound, "/app/") })
			se.Router.GET("/{$}", func(e *core.RequestEvent) error {
				return serveLanding(e, consoleDir)
			})
			return se.Next()
		})
	}

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}

// serveLanding sends the public page. The sizes block is filled on each request from the
// public tier groups, so a change in the console shows up without a new frontend build.
func serveLanding(e *core.RequestEvent, consoleDir string) error {
	raw, err := os.ReadFile(filepath.Join(consoleDir, "landing.html"))
	if err != nil {
		return e.Redirect(http.StatusFound, "/app/")
	}
	page := string(raw)
	const marker = "<!-- angel-sizes -->"
	if strings.Contains(page, marker) {
		models, err := platform.ListModels(e.App)
		if err != nil {
			return err
		}
		fragment, err := platform.RenderSizes(models)
		if err != nil {
			return err
		}
		page = strings.Replace(page, marker, fragment, 1)
	}
	e.Response.Header().Set("Cache-Control", "no-cache")
	return e.HTML(http.StatusOK, page)
}
