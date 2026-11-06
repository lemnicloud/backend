// Package platform holds angelcloud's backend logic on top of PocketBase:
// record hooks, the config revision, and the internal API used by runners.
package platform

import (
	"context"
	"sync"
	"time"

	"github.com/pocketbase/pocketbase/apis"
	"github.com/pocketbase/pocketbase/core"
)

// Platform carries state shared by hooks and handlers.
type Platform struct {
	app          core.App
	notifier     *notifier
	edgeNotifier *notifier
	shells       *shellHub
	files        *fileHub

	// Serializes Grafana setup, so two first visits don't both create a namespace's org.
	monitoringMu sync.Mutex

	// Series that recently had cells, kept at 0 for serviceCellZeroFor after they drop off.
	cellSeriesMu   sync.Mutex
	cellSeriesSeen map[serviceCellSeries]time.Time

	grpcCfg   GRPCConfig
	grpcOnce  sync.Once
	runnerSrv *runnerServer
}

// Register binds every hook and route to app.
func Register(app core.App) *Platform {
	p := &Platform{app: app, notifier: newNotifier(), edgeNotifier: newNotifier(), shells: newShellHub(), files: newFileHub()}

	p.bindRevision()
	p.bindNames()
	p.bindNamespaces()
	p.bindCredits()
	p.bindServices()
	p.bindNetworks()
	p.bindVolumes()
	p.bindRuntimes()
	p.bindPlatformConfig()
	p.bindTierGroups()
	p.bindVerified()
	p.bindDeploys()
	p.bindEdges()
	p.bindDomains()
	p.bindMonitoring()

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		p.bindFileRoutes(se)
		se.Router.POST("/api/services/{id}/deploy", requireVerified(p.deploy)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/deployed-source", p.deployedSource).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/releases/{release}/build-log", p.releaseBuildLog).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/domains", requireVerified(p.createDomain)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/verification", requireVerified(p.setDomainVerification)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/redirect", requireVerified(p.setDomainRedirect)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/certificate", requireVerified(p.putDomainCertificate)).Bind(apis.RequireAuth("users"))
		se.Router.DELETE("/api/services/{id}/domains/{domain}/certificate", requireVerified(p.automaticDomainCertificate)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/domains/{domain}/check", requireVerified(p.checkDomain)).Bind(apis.RequireAuth("users"))
		se.Router.DELETE("/api/services/{id}/domains/{domain}", requireVerified(p.deleteDomain)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/metrics", p.serviceCellsMetric)
		se.Router.GET("/api/platform/info", p.info).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/platform/models", p.models).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/env", requireVerified(p.putEnv)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/shell", requireVerified(p.openShell)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/shells/{ticket}", p.shellUser)
		se.Router.GET("/api/namespaces/{id}/usage", p.namespaceUsageHandler).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/namespaces/{id}/members", p.listNamespaceMembers).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/namespaces/{id}/members", requireVerified(p.addNamespaceMember)).Bind(apis.RequireAuth("users"))
		// The console's token comes in the form body: the monitoring frame can't send headers.
		se.Router.POST("/api/monitoring/services/{id}", p.openMonitoring)
		se.Router.GET("/api/monitoring/verify", p.verifyMonitoring)

		internal := se.Router.Group("/internal")
		internal.POST("/runners/register", p.registerRunner)
		internal.GET("/tls/ask", p.tlsAsk)

		runner := internal.Group("")
		runner.Bind(apis.RequireAuth("runners"))
		runner.POST("/heartbeat", p.heartbeat)
		runner.GET("/watch", p.watch)
		runner.POST("/cells/{id}/status", p.cellStatus)
		runner.POST("/releases/{id}/status", p.releaseStatus)
		runner.POST("/runtime-versions/{id}/status", p.runtimeVersionStatus)
		runner.POST("/volumes/{id}/status", p.volumeStatus)
		runner.GET("/file-operations", p.filePoll)
		runner.GET("/file-operations/{id}", p.fileRunner)
		runner.GET("/shells", p.shellPoll)
		runner.GET("/shells/{id}", p.shellRunner)
		if err := p.serveGRPC(); err != nil {
			return err
		}

		ctx, cancel := context.WithCancel(context.Background())
		domainDone := make(chan struct{})
		go func() { defer close(domainDone); p.runDomainChecks(ctx) }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			p.runEdgeReconciler(ctx)
		}()
		app.OnTerminate().BindFunc(func(te *core.TerminateEvent) error {
			p.stopGRPC()
			p.files.mu.Lock()
			select {
			case <-p.files.stop:
			default:
				close(p.files.stop)
			}
			p.files.mu.Unlock()
			p.files.active.Wait()
			cancel()
			// PocketBase clears its database handles downstream of this hook.
			// Cancellation alone doesn't stop an in-flight reconciliation.
			<-done
			<-domainDone
			return te.Next()
		})

		return se.Next()
	})

	return p
}
