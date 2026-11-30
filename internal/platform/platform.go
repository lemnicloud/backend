// Package platform holds angelcloud's backend logic on top of PocketBase:
// record hooks, the config revision, and the runner gRPC service.
package platform

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Platform carries state shared by hooks and handlers.
type Platform struct {
	driveAuth         driveAuthorizations
	scheduledMu       sync.Mutex
	scheduledStopped  atomic.Bool
	scheduledHandlers map[string]scheduledJobHandler

	app          core.App
	notifier     *notifier
	edgeNotifier *notifier
	// The last snapshot each edge's watch stream sent, by edge id: *edgeSentState.
	edgeSent sync.Map
	shells   *shellHub
	files    *fileHub

	// Series that recently had cells, kept at 0 for serviceCellZeroFor after they drop off.
	cellSeriesMu   sync.Mutex
	cellSeriesSeen map[serviceCellSeries]time.Time

	// Repository checks waiting for a runner's answer. probeRepo runs one; tests replace it.
	rpcHub    serviceRPCHub
	gitProbes gitProbes
	probeRepo gitProbeFunc

	edgeCertificates *edgeCertificateManager

	grpcCfg   GRPCConfig
	grpcOnce  sync.Once
	runnerSrv *runnerServer

	// One lock and last setup time per namespace's Grafana org.
	monitoringMu    sync.Mutex
	monitoringSetup map[string]*grafanaSetup

	favicons favicons

	// Webhook deliveries per webhook, and failed ones (bad secret, unknown webhook) per
	// webhook and client IP.
	webhookLimits   *tokenBuckets
	webhookFailures *tokenBuckets

	// Bumped when anything in the S3 storage policy may have changed. Heartbeats don't
	// bump it, so storage watchers only render the policy when it can differ.
	storageRev atomic.Int64
}

// Register binds every hook and route to app.
func Register(app core.App) *Platform {
	p := &Platform{app: app, notifier: newNotifier(), edgeNotifier: newNotifier(), shells: newShellHub(), files: newFileHub(),
		webhookLimits: newTokenBuckets(5, 12*time.Second), webhookFailures: newTokenBuckets(20, 3*time.Second)}

	p.edgeCertificates = newEdgeCertificateManager()
	// A changed domain, for example one now pointed at the edge, is tried on the next pass.
	// HTTPS checks save domains often, so only fields that change routing or DNS count.
	clearCertificateBackoff := func(e *core.RecordEvent) error {
		changed := e.Record.IsNew()
		for _, f := range []string{"hostname", "service", "verified_target", "verification_method", "certificate_mode", "dns_failed_since"} {
			if fmt.Sprint(e.Record.Original().Get(f)) != fmt.Sprint(e.Record.Get(f)) {
				changed = true
			}
		}
		if changed {
			p.edgeCertificates.clearBackoff(e.Record.GetString("hostname"))
		}
		return e.Next()
	}
	p.app.OnRecordAfterCreateSuccess("domains").BindFunc(clearCertificateBackoff)
	p.app.OnRecordAfterUpdateSuccess("domains").BindFunc(clearCertificateBackoff)
	p.probeRepo = newGitProbe(p)

	p.bindSealedFields() // before anything else that sees a record being written
	p.bindRevision()
	p.bindStorageRevision()
	p.bindNames()
	p.bindNamespaces()
	p.bindCredits()
	p.bindCreditCodes()
	p.bindServices()
	p.bindBranches()
	p.bindNetworks()
	p.bindVolumes()
	p.scheduledHandlers = map[string]scheduledJobHandler{"volume.snapshot": snapshotJobHandler{p: p}, "volume.export": backupJobHandler{p: p}}
	p.bindScheduledJobs()
	p.bindRuntimes()
	p.bindRuntimeUpdates()
	p.bindPlatformConfig()
	p.bindTierGroups()
	p.bindApproved()
	bindAPIKeyRecordWrites(app)
	p.bindDeploys()
	p.bindEdges()
	p.bindDomains()
	p.bindDemo()
	p.app.Cron().MustAdd("sweepRepoDatasets", "17 * * * *", func() {
		if err := sweepRepoDatasets(p.app, time.Now()); err != nil {
			p.app.Logger().Error("sweeping repository datasets", "error", err)
		}
	})
	p.bindMonitoring()
	p.bindWebhooks()
	p.bindActivity()
	p.bindStorageActivity()

	app.OnServe().BindFunc(func(se *core.ServeEvent) error {
		if err := checkPlatformKey(se.App); err != nil {
			return err
		}
		if err := p.bindServiceOperationRoutes(se); err != nil {
			return err
		}
		p.bindFileRoutes(se)
		p.bindVolumeSnapshots(se)
		p.bindScheduledJobRoutes(se)
		p.bindBackupConnections(se)
		p.bindSecretRoutes(se)
		p.bindWebhookRoutes(se)
		p.bindCaptcha(se)
		bindAPIKeys(se)
		se.Router.GET("/api/services/{id}/traffic-configs", p.serviceTrafficConfigs).Bind(apis.RequireAuth("users"))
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
		se.Router.GET("/api/namespaces/{id}/service-options", p.serviceOptions).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/namespaces/{id}/latest-deployments", p.latestDeployments).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/namespaces/{id}/usage", p.namespaceUsageHandler).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/namespaces/{id}/members", p.listNamespaceMembers).Bind(apis.RequireAuth("users"))
		se.Router.POST("/api/namespaces/{id}/members", requireApproved(p.addNamespaceMember)).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/monitoring/services/{id}", p.monitoringDashboardURL).Bind(apis.RequireAuth("users"))
		se.Router.GET("/api/monitoring/verify", p.verifyMonitoring)

		if err := p.serveGRPC(); err != nil {
			return err
		}

		ctx, cancel := context.WithCancel(context.Background())
		certDone := make(chan struct{})
		go func() { defer close(certDone); p.runEdgeCertificates(ctx) }()
		domainDone := make(chan struct{})
		go func() { defer close(domainDone); p.runDomainChecks(ctx) }()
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
			<-domainDone
			<-certDone
			return te.Next()
		})

		return se.Next()
	})

	return p
}
