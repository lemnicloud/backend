// Package platform holds angelcloud's backend logic on top of PocketBase:
// record hooks, the config revision, and the runner gRPC service.
package platform

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"angelcloud/backend/internal/pbauth"

	"ganigeorgiev.com/pocketbase/pocketbase/apis"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// Platform carries state shared by hooks and handlers.
type Platform struct {
	driveAuth         driveAuthorizations
	githubAuth        githubAuthorizations
	scheduledMu       sync.Mutex
	scheduledStopped  atomic.Bool
	scheduledHandlers map[string]scheduledJobHandler

	oauth           *pbauth.Provider
	oauthDelegation sync.Map
	oauthIssuer     string

	app          core.App
	notifier     *notifier
	edgeNotifier *notifier
	// The last snapshot each edge's watch stream sent, by edge id: *edgeSentState.
	edgeSent sync.Map
	shells   *shellHub
	files    *fileHub

	// Series that recently had cells, kept at 0 for serviceCellZeroFor after they drop off.
	interactiveMu  sync.Mutex
	interactive    map[string]int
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
	webhookLimits *tokenBuckets
	// GitHub App webhook failures and deliveries.
	githubFailures     *tokenBuckets
	githubLimits       *tokenBuckets
	githubWake         chan struct{}
	githubCheckWake    chan string
	githubCheckPending sync.Map
	// githubBackground tracks GitHub calls started from hooks, such as cancelling the checks
	// of a deleted service, so tests can wait for them.
	githubBackground sync.WaitGroup
	// probeLimits allows a burst of probes per service, then one every six seconds.
	probeLimits *tokenBuckets
	// probeClient replaces the edge client in tests.
	probeClient     *http.Client
	webhookFailures *tokenBuckets

	// Bumped when anything in the S3 storage policy may have changed. Heartbeats don't
	// bump it, so storage watchers only render the policy when it can differ.
	storageRev atomic.Int64
}

// Register binds every hook and route to app.
func Register(app core.App) *Platform {
	p := &Platform{app: app, notifier: newNotifier(), edgeNotifier: newNotifier(), shells: newShellHub(), files: newFileHub(),
		webhookLimits: newTokenBuckets(5, 12*time.Second), webhookFailures: newTokenBuckets(20, 3*time.Second),
		probeLimits:    newTokenBuckets(10, 6*time.Second),
		githubFailures: newTokenBuckets(20, 3*time.Second), githubLimits: newTokenBuckets(30, 2*time.Second),
		githubWake: make(chan struct{}, 1), githubCheckWake: make(chan string, 256)}
	oauthIPLimits, oauthClientLimits := newTokenBuckets(200, time.Second), newTokenBuckets(75, time.Second)
	// Registrations: Gemini registers from Google's shared addresses, so allow bursts.
	registerLimits := newTokenBuckets(60, time.Second)
	p.oauthIssuer = configuredOAuthIssuer()
	p.oauth = pbauth.Register(app, pbauth.Config{
		Issuer: p.oauthIssuer, Users: "users", ConsentURL: "/app/consent/{handle}",
		Scopes:          []string{"namespaces:read", "namespaces:write", "namespaces:delete"},
		Resources:       map[string]string{"api": p.oauthIssuer + "/api", "mcp": p.oauthIssuer + "/mcp"},
		Approved:        func(user *core.Record) bool { return user.GetBool("approved") },
		Approve:         approveOAuthKey,
		Choices:         oauthNamespaceChoices,
		Claims:          p.oauthIdentityClaims,
		VerifiedClients: oauthVerifiedClients,
		RegisterLimit:   registerLimits.take,
		IdentityEnabled: oauthIdentityEnabled,
		Limit: func(address, client string) time.Duration {
			if wait := oauthIPLimits.take(address); wait != 0 {
				return wait
			}
			return oauthClientLimits.take(address + "|" + client)
		},
	})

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
	p.bindServiceLabels()
	p.bindNamespaces()
	p.bindCredits()
	p.bindCreditCodes()
	p.bindServices()
	p.bindOnDemand()
	p.bindBranches()
	p.bindNetworks()
	p.bindPages()
	p.bindVolumes()
	p.scheduledHandlers = map[string]scheduledJobHandler{"volume.snapshot": snapshotJobHandler{p: p}, "volume.export": backupJobHandler{p: p}}
	p.bindScheduledJobs()
	p.bindRuntimes()
	p.bindServiceTemplates()
	p.bindRuntimeUpdates()
	p.bindPlatformConfig()
	p.bindTierGroups()
	p.bindRegions()
	p.bindApproved()
	bindKeyRecordWrites(app)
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
	p.bindGitHubChecks()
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
		p.bindGitHub(se)
		p.bindSecretRoutes(se)
		p.bindWebhookRoutes(se)
		p.bindCaptcha(se)
		p.bindAPIKeys(se)
		bindUserAPIKeys(se)
		bindAPIFormats(se)
		p.bindMCP(se)
		p.bindOAuthResources(se)
		bindOAuthConnections(se)
		r := newRoutes(se)
		r.GET("/.well-known/oauth-authorization-server", p.oauth.Metadata, publicAccess())
		r.GET("/.well-known/openid-configuration", p.oauth.IdentityMetadata, publicAccess())
		r.GET("/oauth/jwks.json", p.oauth.JWKS, publicAccess())
		r.GET("/oauth/userinfo", p.oauth.UserInfo, publicAccess()).Unbind(apis.DefaultActivityLoggerMiddlewareId, apis.DefaultLoadAuthTokenMiddlewareId, apis.DefaultRejectUnknownTokenMiddlewareId)
		r.POST("/oauth/userinfo", p.oauth.UserInfo, publicAccess()).Bind(apis.BodyLimit(4096)).Unbind(apis.DefaultActivityLoggerMiddlewareId, apis.DefaultLoadAuthTokenMiddlewareId, apis.DefaultRejectUnknownTokenMiddlewareId)
		r.GET("/oauth/authorize", p.oauth.Authorize, publicAccess()).Unbind(apis.DefaultActivityLoggerMiddlewareId)
		r.POST("/oauth/authorize", p.oauth.Authorize, publicAccess()).Bind(apis.BodyLimit(16 << 10)).Unbind(apis.DefaultActivityLoggerMiddlewareId)
		r.POST("/oauth/register", p.oauth.RegisterClient, publicAccess()).Bind(apis.BodyLimit(16<<10)).Unbind(apis.DefaultActivityLoggerMiddlewareId, apis.DefaultLoadAuthTokenMiddlewareId, apis.DefaultRejectUnknownTokenMiddlewareId)
		r.POST("/oauth/token", p.oauth.Token, publicAccess()).Bind(apis.BodyLimit(16<<10)).Unbind(apis.DefaultActivityLoggerMiddlewareId, apis.DefaultLoadAuthTokenMiddlewareId, apis.DefaultRejectUnknownTokenMiddlewareId)
		r.POST("/oauth/revoke", p.oauth.Revoke, publicAccess()).Bind(apis.BodyLimit(16<<10)).Unbind(apis.DefaultActivityLoggerMiddlewareId, apis.DefaultLoadAuthTokenMiddlewareId, apis.DefaultRejectUnknownTokenMiddlewareId)
		r.GET("/api/oauth/consent/{handle}", p.oauth.Consent, publicAccess()).Unbind(apis.DefaultActivityLoggerMiddlewareId)
		r.POST("/api/oauth/consent/{handle}", p.oauth.Consent, userOnly()).Bind(apis.BodyLimit(4096)).Unbind(apis.DefaultActivityLoggerMiddlewareId)
		svc, ns := servicePath("id"), namespacePath("id")
		pg := recordPath("pages", "id")
		r.GET("/api/services/{id}/traffic-configs", p.serviceTrafficConfigs, readAccess(svc))
		r.POST("/api/services/{id}/deploy", requireApproved(p.deploy), writeAccess(svc).logs("deployment.requested"))
		r.POST("/api/services/{id}/branches", requireApproved(p.createBranch), writeAccess(svc).logs("service.branch_created")).Bind(apis.BodyLimit(1 << 20))
		r.POST("/api/services/{id}/build-cache/clear", requireApproved(p.clearBuildCache), writeAccess(svc).logs("service.build_cache_clear_requested"))
		r.POST("/api/services/{id}/repo/reset", requireApproved(p.resetRepository), writeAccess(svc).logs("service.repository_reset_requested"))
		r.GET("/api/services/{id}/source", p.readEditorSource, readAccess(svc))
		r.POST("/api/services/{id}/source/search", p.grepEditorSource, readAccess(svc)).Bind(apis.BodyLimit(8 << 10))
		r.PATCH("/api/services/{id}/source", requireApproved(p.replaceEditorSource), writeAccess(svc).logs("service.source_replaced")).Bind(apis.BodyLimit(4 << 20))
		r.GET("/api/services/{id}/deployed-source", p.deployedSource, readAccess(svc))
		r.GET("/api/services/{id}/favicon", p.serviceFavicon, readAccess(svc))
		r.GET("/api/services/{id}/probe", p.probeService, readAccess(svc))
		r.GET("/api/services/{id}/releases/{release}/build-log", p.releaseBuildLog, readAccess(svc))
		r.GET("/api/namespaces/{id}/services/{service}/observe", p.serviceObserve, readAccess(ns))
		r.GET("/api/namespaces/{id}/services/{service}/logs", p.serviceLogs, readAccess(ns))
		r.GET("/api/namespaces/{id}/services/{service}/metrics", p.serviceMetrics, readAccess(ns))
		r.POST("/api/services/{id}/domains", requireApproved(p.createDomain), writeAccess(svc).logs("domain.created"))
		r.PUT("/api/services/{id}/domains/{domain}/verification", requireApproved(p.setDomainVerification), writeAccess(svc).logs("domain.verification_updated"))
		r.PUT("/api/services/{id}/domains/{domain}/redirect", requireApproved(p.setDomainRedirect), writeAccess(svc).logs("domain.redirect_updated"))
		r.PUT("/api/services/{id}/domains/{domain}/certificate", requireApproved(p.putDomainCertificate), writeAccess(svc).logs("domain.certificate_updated"))
		// Removing an uploaded certificate deletes stored key material.
		r.DELETE("/api/services/{id}/domains/{domain}/certificate", requireApproved(p.automaticDomainCertificate), deleteAccess(svc).logs("domain.certificate_removed"))
		r.POST("/api/services/{id}/domains/{domain}/check", requireApproved(p.checkDomain), writeAccess(svc).logs("domain.check_requested"))
		r.DELETE("/api/services/{id}/domains/{domain}", requireApproved(p.deleteDomain), deleteAccess(svc).logs("domain.deleted"))
		r.POST("/api/pages/{id}/domains", requireApproved(p.createPageDomain), writeAccess(pg).logs("domain.created"))
		r.PUT("/api/pages/{id}/domains/{domain}/verification", requireApproved(p.setPageDomainVerification), writeAccess(pg).logs("domain.verification_updated"))
		r.PUT("/api/pages/{id}/domains/{domain}/redirect", requireApproved(p.setPageDomainRedirect), writeAccess(pg).logs("domain.redirect_updated"))
		r.PUT("/api/pages/{id}/domains/{domain}/certificate", requireApproved(p.putPageDomainCertificate), writeAccess(pg).logs("domain.certificate_updated"))
		// Removing an uploaded certificate deletes stored key material.
		r.DELETE("/api/pages/{id}/domains/{domain}/certificate", requireApproved(p.automaticPageDomainCertificate), deleteAccess(pg).logs("domain.certificate_removed"))
		r.POST("/api/pages/{id}/domains/{domain}/check", requireApproved(p.checkPageDomain), writeAccess(pg).logs("domain.check_requested"))
		r.DELETE("/api/pages/{id}/domains/{domain}", requireApproved(p.deletePageDomain), deleteAccess(pg).logs("domain.deleted"))
		r.POST("/api/services/{id}/routes", requireApproved(p.createServiceRoute), writeAccess(svc).logs("route.created"))
		r.DELETE("/api/services/{id}/routes/{route}", requireApproved(p.deleteServiceRoute), deleteAccess(svc).logs("route.deleted"))
		r.GET("/metrics", p.platformMetrics, publicAccess())
		r.GET("/api/platform/info", p.info, globalRead())
		r.GET("/api/whoami", p.whoami, globalRead())
		r.POST("/api/credits/redeem", requireApproved(p.redeemCreditCodeRequest), userOnly()).Bind(apis.BodyLimit(1 << 16))
		r.GET("/api/platform/models", p.models, globalRead())
		r.GET("/api/platform/runtimes", p.runtimes, globalRead())
		r.GET("/api/platform/regions", p.regions, globalRead())
		// For the console, which runs the templates.
		r.GET("/api/platform/service-templates", p.serviceTemplates, userOnly())
		r.GET("/api/services/{id}/env", p.getEnv, readAccess(svc))
		r.PUT("/api/services/{id}/env", requireApproved(p.putEnv), writeAccess(svc).logs("environment.updated"))
		r.PATCH("/api/services/{id}/env", requireApproved(p.patchEnv), writeAccess(svc).logs("environment.updated"))
		// The shell runs commands in the service's cells.
		r.POST("/api/services/{id}/shell", requireApproved(p.openShell), writeAccess(svc).logs("service.shell"))
		r.POST("/api/services/{id}/exec", requireApproved(p.execCommand), writeAccess(svc).logs("service.exec"))
		r.GET("/api/shells/{ticket}", p.shellUser, publicAccess())
		r.GET("/api/namespaces/{id}/service-options", p.serviceOptions, readAccess(ns))
		r.GET("/api/namespaces/{id}/resolve", p.resolve, readAccess(ns))
		r.GET("/api/namespaces/{id}/latest-deployments", p.latestDeployments, readAccess(ns))
		r.GET("/api/namespaces/{id}/usage", p.namespaceUsageHandler, readAccess(ns))
		r.GET("/api/namespaces/{id}/members", p.listNamespaceMembers, readAccess(ns))
		r.POST("/api/namespaces/{id}/members", requireApproved(p.addNamespaceMember), writeAccess(ns).logs("member.added"))
		// The dashboard link signs the viewer in to Grafana.
		r.GET("/api/monitoring/services/{id}", p.monitoringDashboardURL, userOnly())
		r.GET("/api/monitoring/verify", p.verifyMonitoring, publicAccess())

		if err := p.serveGRPC(); err != nil {
			return err
		}

		ctx, cancel := context.WithCancel(context.Background())
		certDone := make(chan struct{})
		go func() { defer close(certDone); p.runEdgeCertificates(ctx) }()
		domainDone := make(chan struct{})
		go func() { defer close(domainDone); p.runDomainChecks(ctx) }()
		githubDone := make(chan struct{})
		go func() { defer close(githubDone); p.runGitHubDeployJob(ctx) }()
		githubChecksDone := make(chan struct{})
		go func() { defer close(githubChecksDone); p.runGitHubChecks(ctx) }()
		githubWarmDone := make(chan struct{})
		go func() { defer close(githubWarmDone); p.runGitHubTokenWarmer(ctx) }()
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
			<-githubDone
			<-githubChecksDone
			<-githubWarmDone
			p.githubBackground.Wait()
			<-certDone
			return te.Next()
		})

		return se.Next()
	})

	return p
}
