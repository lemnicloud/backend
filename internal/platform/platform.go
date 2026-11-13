// Package platform holds angelcloud's backend logic on top of PocketBase:
// record hooks, the config revision, and the runner gRPC service.
package platform

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/hook"
)

// Platform carries state shared by hooks and handlers.
type Platform struct {
	scheduledMu       sync.Mutex
	scheduledStopped  atomic.Bool
	scheduledHandlers map[string]scheduledJobHandler

	app          core.App
	notifier     *notifier
	edgeNotifier *notifier
	shells       *shellHub
	files        *fileHub

	// Series that recently had cells, kept at 0 for serviceCellZeroFor after they drop off.
	cellSeriesMu   sync.Mutex
	cellSeriesSeen map[serviceCellSeries]time.Time

	// Decoded S3 object bytes. Process-local, reset on restart, scraped from /metrics.
	s3Transfers s3TransferMetrics

	// Repository checks waiting for a runner's answer. probeRepo runs one; tests replace it.
	gitProbes gitProbes
	probeRepo gitProbeFunc

	grpcCfg   GRPCConfig
	grpcOnce  sync.Once
	runnerSrv *runnerServer

	storageKeys storageKeyCache
	// storage.domain, read on every request to tell S3 hosts apart. Set when the server
	// starts and by a hook whenever the config record changes.
	storageDomain atomic.Pointer[string]

	// One lock and last setup time per namespace's Grafana org.
	monitoringMu    sync.Mutex
	monitoringSetup map[string]*grafanaSetup

	favicons favicons

	// Webhook deliveries per webhook, and failed ones (bad secret, unknown webhook) per client IP.
	webhookLimits   *tokenBuckets
	webhookFailures *tokenBuckets
}

// Register binds every hook and route to app.
func Register(app core.App) *Platform {
	p := &Platform{app: app, notifier: newNotifier(), edgeNotifier: newNotifier(), shells: newShellHub(), files: newFileHub(),
		webhookLimits: newTokenBuckets(5, 12*time.Second), webhookFailures: newTokenBuckets(20, 3*time.Second)}

	p.probeRepo = newGitProbe(p)

	p.bindSealedFields() // before anything else that sees a record being written
	p.bindRevision()
	p.bindNames()
	p.bindNamespaces()
	p.bindCredits()
	p.bindCreditCodes()
	p.bindServices()
	p.bindBranches()
	p.bindNetworks()
	p.bindVolumes()
	p.scheduledHandlers = map[string]scheduledJobHandler{"volume.snapshot": snapshotJobHandler{p: p}}
	p.bindScheduledJobs()
	p.bindRuntimes()
	p.bindRuntimeUpdates()
	p.bindPlatformConfig()
	p.bindTierGroups()
	p.bindApproved()
	p.bindDeploys()
	p.bindEdges()
	p.bindDomains()
	p.app.Cron().MustAdd("sweepRepoDatasets", "17 * * * *", func() {
		if err := sweepRepoDatasets(p.app, time.Now()); err != nil {
			p.app.Logger().Error("sweeping repository datasets", "error", err)
		}
	})
	p.bindMonitoring()
	p.bindWebhooks()
	p.bindActivity()

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := checkPlatformKey(se.App); err != nil {
			return err
		}
		p.loadStorageDomain(se.App)
		// Before PocketBase's body limit: S3 objects can be any size, and uploads are streamed.
		se.Router.Bind(&hook.Handler[*core.RequestEvent]{
			Id:       "angelStorageHost",
			Priority: apis.DefaultBodyLimitMiddlewarePriority - 1,
			Func: func(e *core.RequestEvent) error {
				if p.storageHost(e.Request.Host) {
					return p.serveS3(e)
				}
				return e.Next()
			},
		})
		p.bindFileRoutes(se)
		p.bindVolumeSnapshots(se)
		p.bindScheduledJobRoutes(se)
		p.bindSecretRoutes(se)
		p.bindWebhookRoutes(se)
		se.Router.POST("/api/services/{id}/deploy", requireApproved(p.deploy)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/branches", requireApproved(p.createBranch)).Bind(apis.RequireAuth("users"), apis.BodyLimit(1<<20))
		se.Router.POST("/api/services/{id}/build-cache/clear", requireApproved(p.clearBuildCache)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/repo/reset", requireApproved(p.resetRepository)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/deployed-source", p.deployedSource).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/favicon", p.serviceFavicon).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/releases/{release}/build-log", p.releaseBuildLog).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/domains", requireApproved(p.createDomain)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/verification", requireApproved(p.setDomainVerification)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/redirect", requireApproved(p.setDomainRedirect)).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/domains/{domain}/certificate", requireApproved(p.putDomainCertificate)).Bind(apis.RequireAuth("users"))
		se.Router.DELETE("/api/services/{id}/domains/{domain}/certificate", requireApproved(p.automaticDomainCertificate)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/domains/{domain}/check", requireApproved(p.checkDomain)).Bind(apis.RequireAuth("users"))
		se.Router.DELETE("/api/services/{id}/domains/{domain}", requireApproved(p.deleteDomain)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/routes", requireApproved(p.createServiceRoute)).Bind(apis.RequireAuth("users"))
		se.Router.DELETE("/api/services/{id}/routes/{route}", requireApproved(p.deleteServiceRoute)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/metrics", p.platformMetrics)
		se.Router.GET("/api/platform/info", p.info).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/credits/redeem", requireApproved(p.redeemCreditCodeRequest)).Bind(apis.RequireAuth("users"), apis.BodyLimit(1<<16))
		se.Router.GET("/api/platform/models", p.models).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/services/{id}/env", p.getEnv).Bind(apis.RequireAuth("users"))
		se.Router.PUT("/api/services/{id}/env", requireApproved(p.putEnv)).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/services/{id}/shell", requireApproved(p.openShell)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/shells/{ticket}", p.shellUser)
		se.Router.GET("/api/namespaces/{id}/usage", p.namespaceUsageHandler).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/namespaces/{id}/members", p.listNamespaceMembers).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/namespaces/{id}/members", requireApproved(p.addNamespaceMember)).Bind(apis.RequireAuth("users"))
		// The console's token comes in the form body: the monitoring frame can't send headers.
		se.Router.POST("/api/monitoring/services/{id}", p.openMonitoring)
		se.Router.GET("/api/monitoring/verify", p.verifyMonitoring)

		internal := se.Router.Group("/internal")
		internal.GET("/tls/ask", p.tlsAsk)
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
