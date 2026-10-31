package main

import (
	"log"
	"net/http"
	"os"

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
			se.Router.GET("/app/{path...}", apis.Static(os.DirFS(consoleDir), true))
			se.Router.GET("/app", func(e *core.RequestEvent) error { return e.Redirect(http.StatusFound, "/app/") })
			se.Router.GET("/{$}", func(e *core.RequestEvent) error { return e.Redirect(http.StatusFound, "/app/") })
			return se.Next()
		})
	}

	if err := app.Start(); err != nil {
		log.Fatal(err)
	}
}
