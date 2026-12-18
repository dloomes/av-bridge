package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/admin"
	"github.com/dloomes/av-bridge-cloud/internal/api"
	"github.com/dloomes/av-bridge-cloud/internal/bridgeauth"
	"github.com/dloomes/av-bridge-cloud/internal/bridgecfg"
	"github.com/dloomes/av-bridge-cloud/internal/collectorha"
	"github.com/dloomes/av-bridge-cloud/internal/collectorupdate"
	"github.com/dloomes/av-bridge-cloud/internal/commands"
	"github.com/dloomes/av-bridge-cloud/internal/config"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/ingest"
	"github.com/dloomes/av-bridge-cloud/internal/maps"
	"github.com/dloomes/av-bridge-cloud/internal/nightly"
	"github.com/dloomes/av-bridge-cloud/internal/notify"
	"github.com/dloomes/av-bridge-cloud/internal/portalapi"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/dloomes/av-bridge-cloud/internal/pubapi"
	"github.com/dloomes/av-bridge-cloud/internal/remote"
	"github.com/dloomes/av-bridge-cloud/internal/retention"
	"github.com/dloomes/av-bridge-cloud/internal/telemetry"
	"github.com/dloomes/av-bridge-cloud/internal/publicapi"
	"github.com/dloomes/av-bridge-cloud/internal/secrets"
	"github.com/dloomes/av-bridge-cloud/internal/collectorhealth"
	"github.com/dloomes/av-bridge-cloud/internal/integrations"
	"github.com/dloomes/av-bridge-cloud/internal/sessioncleanup"
	"github.com/dloomes/av-bridge-cloud/internal/wsfanout"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	cfg, err := config.FromEnv()
	if err != nil {
		log.Error("config", "error", err)
		os.Exit(1)
	}

	cipher, err := secrets.NewAESGCMFromHexKey(cfg.SecretKeyHex)
	if err != nil {
		log.Error("cipher", "error", err)
		os.Exit(1)
	}

	ctx := context.Background()

	// Wait for Postgres on the migration DSN before doing any DDL — compose's
	// healthcheck only proves it accepts connections, not that this binary can
	// auth. Then apply embedded migrations (creates roles + schema on a fresh
	// volume; baselines an existing volume; applies new versions otherwise).
	if err := db.WaitForDSN(ctx, cfg.MigrationDSN, 30*time.Second, log); err != nil {
		log.Error("migration DB not reachable", "error", err)
		os.Exit(1)
	}
	if err := db.Migrate(ctx, cfg.MigrationDSN, log); err != nil {
		log.Error("migrate", "error", err)
		os.Exit(1)
	}

	if cfg.DBAppAdminPassword != "" && cfg.DBAppTenantPassword != "" {
		if err := db.SetRolePasswords(ctx, cfg.MigrationDSN, cfg.DBAppAdminPassword, cfg.DBAppTenantPassword); err != nil {
			log.Error("set app role passwords", "error", err)
			os.Exit(1)
		}
		log.Info("app role passwords set from configuration")
	}

	store, err := db.New(ctx, cfg.AdminDSN, cfg.TenantDSN)
	if err != nil {
		log.Error("db connect", "error", err)
		os.Exit(1)
	}
	defer store.Close()

	if err := store.WaitReady(ctx, 30*time.Second); err != nil {
		log.Error("db not ready", "error", err)
		os.Exit(1)
	}

	// The vendor tenant row must exist in every environment: vendor users and
	// role mappings reference it, and only the PoC bootstrap used to create it.
	if err := store.EnsureVendorTenant(ctx, cfg.EntraVendorTenantID); err != nil {
		log.Error("ensure vendor tenant", "error", err)
		os.Exit(1)
	}

	if cfg.BootstrapPoC {
		if err := store.BootstrapPoC(ctx, cipher, cfg.PoCBridgeID, cfg.PoCCustomerName, cfg.PoCHMACSecret); err != nil {
			log.Error("poc bootstrap", "error", err)
			os.Exit(1)
		}
		log.Info("poc tenant bootstrapped", "bridge_collector_id", cfg.PoCBridgeID)
	}

	// Vendor admin seed — create a helpdesk login on first boot so an
	// operator can sign in via local auth without needing a portal user CRUD
	// UI. Idempotent: never overwrites an existing row.
	if cfg.VendorAdminEmail != "" && cfg.VendorAdminPassword != "" {
		created, err := store.SeedLocalUser(ctx, db.SeedLocalUserOptions{
			Email:          cfg.VendorAdminEmail,
			Password:       cfg.VendorAdminPassword,
			FullName:       cfg.VendorAdminName,
			Role:           "admin",
			VendorTenantID: db.PocVendorTenantUUID(),
		})
		if err != nil {
			log.Error("seed vendor admin", "error", err)
			os.Exit(1)
		}
		if created {
			log.Info("seeded vendor admin", "email", cfg.VendorAdminEmail)
		} else {
			log.Info("vendor admin already exists — password not touched", "email", cfg.VendorAdminEmail)
		}
	}

	// Live-event fan-out: ingest publishes, portal /ws/events subscribes.
	// Single hub is shared so events from ingest reach subscribed portals.
	hub := wsfanout.NewHub(log)
	// The relay carries events and customer closes through Postgres so
	// browsers on every web copy get them; /ws/events itself stays on hub.
	relay := wsfanout.NewRelay(store.AdminPool(), hub, log)

	// Outbound notification dispatcher. SMTPHost empty → email sends log
	// instead of fail (dev convenience). Real deployments configure SMTP
	// via POC_SMTP_* env vars; Teams/webhook channels work either way.
	senders := notify.NewSenders(notify.SMTPConfig{
		Host:     cfg.SMTPHost,
		Port:     cfg.SMTPPort,
		Username: cfg.SMTPUsername,
		Password: cfg.SMTPPassword,
		From:     cfg.SMTPFrom,
	}, log)
	dispatcher := notify.NewDispatcher(store.AdminPool(), senders, log)
	// ServiceNow channels open an incident per alert and resolve it when the
	// alert clears; the integration password is stored AES-GCM encrypted.
	dispatcher.SetServiceNow(notify.NewServiceNow(cipher.Decrypt))
	if cfg.SMTPHost == "" {
		log.Info("notify: SMTP not configured — email channels run in dry-run mode (logs only)")
	} else {
		log.Info("notify: SMTP configured", "host", cfg.SMTPHost, "from", cfg.SMTPFrom)
	}

	// Nightly morning digest sender — constructed early so the portal
	// send-now endpoint can call into it. The goroutine is started later
	// alongside the other background loops so all share the same shutdown
	// context. See docs/nightly-lifecycle-spec.md §10.1.
	nightlyDigest := nightly.NewDigestSender(
		store.AdminPool(),
		nightly.DigestConfig{
			TickInterval:    cfg.NightlyDigestTickInterval,
			SendAfterOffset: cfg.NightlyDigestSendAfterOffset,
			SMTP: notify.SMTPConfig{
				Host:     cfg.SMTPHost,
				Port:     cfg.SMTPPort,
				Username: cfg.SMTPUsername,
				Password: cfg.SMTPPassword,
				From:     cfg.SMTPFrom,
			},
		},
		log,
	)

	// Teams Rooms a Collector reads directly (mtr_windows) get the same
	// alerts as Poly Lens rooms, evaluated by ingest after each push.
	h := ingest.NewHandler(store, cipher, relay, dispatcher, log).
		SetTeamsRoomAlerter(integrations.NewAlerter(store.AdminPool(), dispatcher, time.Now, log))

	// Shared shutdown-context for every background goroutine (sweeper,
	// session cleaner, nightly scheduler + digest + executor). Cancel
	// once during SIGINT/SIGTERM and every loop stops. Created up here
	// (rather than after the API server construction like it used to)
	// because the routine executor needs it at construction time — and
	// the portal handler needs the executor to wire the run-now
	// endpoint. Everything else that consumed sweeperCtx before still
	// works because we don't cancel it here.
	sweeperCtx, stopSweeper := context.WithCancel(context.Background())
	defer stopSweeper()

	// Runs in every role: each web copy must receive live events.
	go relay.Run(sweeperCtx)

	// Collector self-update: the release bundled into this image at
	// /downloads (manifest.json written and signed at build time).
	bundled, err := collectorupdate.LoadRelease("/downloads/manifest.json")
	if err != nil {
		log.Warn("collector release manifest unreadable — updates disabled", "error", err)
	}
	collectorUpdates := collectorupdate.NewService(store, bundled, log)
	if bundled != nil {
		log.Info("collector release bundled", "version", bundled.Version, "signed", bundled.Signed())
	} else {
		log.Info("no collector release bundled — updates disabled")
	}
	log.Info("role", "role", cfg.Role)
	background := cfg.Role.RunsBackground()
	if background {
		go collectorUpdates.Run(sweeperCtx)
	}
	// Telemetry: daily summaries for reports, and raw readings pruned
	// after TELEMETRY_RETENTION_DAYS (default 90).
	if background {
		go telemetry.New(store.AdminPool(), cfg.TelemetryRetentionDays, log).Run(sweeperCtx)
	}
	// Retention: audit log, alerts, events, commands, Room Readiness runs
	// and remote sessions deleted after their published periods.
	if background {
		go retention.New(store.AdminPool(), log).Run(sweeperCtx)
	}

	// Routine executor — Phase B slice 1. Constructed early so the
	// portal handler can hold a reference for the run-now endpoint.
	// Goroutine work is entirely lazy: it only spawns when the
	// scheduler or run-now hands off a specific run. See
	// internal/nightly/executor.go.
	nightlyExecutor := nightly.NewExecutor(
		store.AdminPool(),
		nightly.ExecutorConfig{
			Enabled:     cfg.NightlyExecEnabled,
			StepTimeout: cfg.NightlyExecStepTimeout,
			DryRun:      cfg.NightlyDryRun,
			StuckAfter:  cfg.NightlyExecStuckAfter,
		},
		log,
		sweeperCtx,
	)
	if cfg.NightlyExecEnabled {
		log.Info("nightly executor enabled",
			"step_timeout", cfg.NightlyExecStepTimeout,
			"stuck_after", cfg.NightlyExecStuckAfter,
			"dry_run_writes", cfg.NightlyDryRun,
		)
	} else {
		log.Info("nightly executor disabled — warming → ready (no testing phase)")
	}

	var adminH http.Handler
	if cfg.AdminAPIToken != "" {
		adminH = admin.NewCollectorHandler(store.AdminPool(), cipher, cfg.AdminAPIToken, log)
		log.Info("admin endpoints enabled", "routes", []string{"POST /admin/collectors"})
	} else {
		log.Warn("ADMIN_API_TOKEN not set — admin endpoints disabled")
	}

	// Remote access: collectors' tunnels, and session addresses proxied
	// through them to devices' web interfaces. Off without ACCESS_DOMAIN
	// (tunnels are still accepted, so collectors don't retry-loop).
	tunnels := remote.NewTunnels(bridgeauth.New(store, cipher, log), log)
	tunnels.SetPresence(store.AdminPool())
	if cfg.Role.ServesTunnels() {
		// Tunnels don't survive a restart; drop rows left by the last run.
		if err := remote.ClearPresence(context.Background(), store.AdminPool()); err != nil {
			log.Warn("clearing tunnel presence failed", "error", err)
		}
	}
	remoteSvc := remote.NewService(store.AdminPool(), tunnels, cfg.AccessDomain, log)
	if remoteSvc.Enabled() {
		log.Info("remote access enabled", "domain", cfg.AccessDomain)
	} else {
		log.Warn("ACCESS_DOMAIN not set — remote access disabled")
	}

	var portalRoutes *api.PortalRoutes
	{
		// Three-tier auth. Local is checked first: session tokens have a
		// distinctive `av_` prefix so mismatches short-circuit without a DB
		// query. Mock-JWT is next for the dev sign-in presets (off unless ALLOW_MOCK_JWT=true). Static token
		// catches the long-form Bearer used by smoke scripts. All three
		// hand back the same Principal shape.
		lookup := portalauth.NewDBTenantLookup(store.AdminPool())
		local := portalauth.NewLocalResolver(store.AdminPool())
		if cfg.AllowMockJWT {
			log.Warn("mock JWT sign-in enabled — dev only, never in production (ALLOW_MOCK_JWT=true)")
		}
		mock := portalauth.NewMockJWTResolver(lookup, cfg.AllowMockJWT)
		// Display links (dashboard wall screens) have their own dsp_ tokens.
		display := portalauth.NewDisplayResolver(store.AdminPool())
		resolver := portalauth.NewChainResolver(withStaticResolver([]portalauth.Resolver{local, display, mock}, cfg)...)
		if staticTokenAllowed(cfg) {
			log.Warn("static portal token accepted (BOOTSTRAP_POC=true) - not for production")
		} else {
			log.Info("static portal token not accepted")
		}

		// Entra vendor SSO — constructed only when ALL four required
		// values are configured. NewEntraVendorHandler returns nil (with
		// a warn log) if any is missing, so downstream registration is a
		// clean nil-check.
		entraVendor := portalapi.NewEntraVendorHandler(
			store,
			cfg.EntraVendorTenantID,
			cfg.EntraVendorClientID,
			cfg.EntraVendorClientSecret,
			cfg.EntraVendorRedirectURI,
			cfg.EntraPortalBaseURL,
			log,
		)

		// Entra customer SSO — M2. One multi-tenant Entra app; the target
		// tenant is looked up per request from customers.entra_tenant_id.
		// Constructed only when ClientID+ClientSecret+RedirectURI are set;
		// nil-check downstream skips route registration when not.
		entraCustomer := portalapi.NewEntraCustomerHandler(
			store,
			cfg.EntraCustomerClientID,
			cfg.EntraCustomerClientSecret,
			cfg.EntraCustomerRedirectURI,
			cfg.EntraPortalBaseURL,
			log,
		).SetBrandedDomain(cfg.BrandedDomain)

		portalRoutes = &api.PortalRoutes{
			Resolver:      resolver,
			Portal:        portalapi.New(store, cipher, dispatcher, nightlyDigest, nightlyExecutor, log).SetCustomerSSO(entraCustomer != nil).SetAllowFakeAdapter(cfg.AllowFakeAdapter).SetCollectorUpdates(collectorUpdates).SetRemoteAccess(remoteSvc).SetLiveEvents(relay),
			WSHub:         hub,
			EntraVendor:   entraVendor,
			EntraCustomer: entraCustomer,
			// Tiles come dozens per pan: cache resolved principals for 60s
			// on the maps routes only (sign-out/revocation lag <= 60s there).
			MapsResolver: portalauth.NewCachingResolver(resolver, 60*time.Second, 10_000),
			Maps: maps.New(maps.Config{
				Bucket:       cfg.MapsBucket,
				LocalDir:     cfg.MapsLocalDir,
				TilesKey:     cfg.MapsTilesKey,
				PostcodesKey: cfg.MapsPostcodesKey,
			}, log),
		}
		entraStatus := "disabled"
		if entraVendor != nil {
			entraStatus = "enabled"
		}
		entraCustomerStatus := "disabled"
		if entraCustomer != nil {
			entraCustomerStatus = "enabled"
		}
		log.Info("portal API enabled",
			"customer_id", cfg.PoCPortalCustomerID, "role", cfg.PoCPortalRole,
			"local_auth", "enabled", "mock_jwt", "enabled",
			"entra_vendor_sso", entraStatus,
			"entra_customer_sso", entraCustomerStatus)
	}

	bridgeCmds := commands.NewBridgeHandler(store, cipher, cfg.BridgePollMaxHold, log)
	bridgeCmds.SetUpdates(collectorUpdates)
	// Warm-standby collector groups: lease on /bridge/poll, devices only
	// to the lease holder on /bridge/config.
	collectorLeases := collectorha.NewManager(store, log)
	bridgeCmds.SetHA(collectorLeases)
	bridgeRoutes := api.BridgeCommandRoutes{
		Poll:         bridgeCmds.Poll,
		Result:       bridgeCmds.PostResult,
		UpdateStatus: bridgeCmds.PostUpdateStatus,
	}

	bridgeCfg := bridgecfg.NewHandler(store, cipher, log)
	bridgeCfg.SetHA(collectorLeases)
	bridgeConfigRoutes := api.BridgeConfigRoutes{
		GetConfig: bridgeCfg.Get,
		PutConfig: bridgeCfg.Put,
	}

	// Pre-login public endpoints — served without auth so the sign-in page
	// hosted at <slug>.<env>.involvecloud.com can render the customer's
	// logo/colours before a token exists, and so a user who has forgotten
	// their password can trigger a reset without a session. See
	// internal/publicapi. The SMTP config + portal base URL are the same
	// values the alerts dispatcher and Entra callback use, so a single
	// pair of env vars keeps reset URLs and reset emails coherent with
	// the rest of the platform.
	customerSSOEnabled := cfg.EntraCustomerClientID != "" &&
		cfg.EntraCustomerClientSecret != "" &&
		cfg.EntraCustomerRedirectURI != ""
	publicH := publicapi.NewHandler(store, log,
		notify.SMTPConfig{
			Host:     cfg.SMTPHost,
			Port:     cfg.SMTPPort,
			Username: cfg.SMTPUsername,
			Password: cfg.SMTPPassword,
			From:     cfg.SMTPFrom,
		},
		cfg.EntraPortalBaseURL,
		customerSSOEnabled,
		cipher,
		cfg.CloudBaseURL,
	).SetBrandedDomain(cfg.BrandedDomain)
	// New users can be emailed a set-password link; the public handler
	// owns the reset tokens and the branded portal address it needs.
	if portalRoutes != nil {
		portalRoutes.Portal.SetInviter(publicH)
	}
	publicRoutes := api.PublicRoutes{
		Branding:               publicH.GetBranding,
		PasswordResetRequest:   publicH.RequestReset,
		PasswordResetComplete:  publicH.CompleteReset,
		MagicLinkConsume:       publicH.ConsumeMagicLink,
		CollectorEnroll:          publicH.EnrollCollector,
		CollectorInstallScript:   publicH.ServeInstallScript,
		CollectorInstallScriptPS: publicH.ServeInstallScriptPS,
		ListDownloads:            publicH.ListDownloads,
		ServeDownload:            publicH.ServeDownload,
		RoadmapShared:            publicH.RoadmapPublic,
	}
	// M4.1: seed the shared magic-link portal base URL used by the
	// mint side of the flow (portalapi). Small package-var setter is
	// cheaper than restructuring the existing portalapi.Handler ctor
	// for one string.
	portalapi.SetMagicLinkPortalBaseURL(cfg.EntraPortalBaseURL)
	portalapi.SetMagicLinkBrandedDomain(cfg.BrandedDomain)

	// Public integration API (/pub/v1). Its own auth resolver keyed on
	// api_tokens rows, independent of the portal session chain. No
	// config gate needed — the resolver just returns 401 if no tokens
	// exist yet, so keeping it always-mounted is fine.
	pubAPIRoutes := &api.PubAPIRoutes{
		Resolver: pubapi.NewResolver(store.AdminPool(), log),
		Handler:  pubapi.New(store, log),
	}

	srv := api.NewServer(cfg.ListenAddr, h, adminH, portalRoutes, pubAPIRoutes, bridgeRoutes, bridgeConfigRoutes, publicRoutes,
		&api.RemoteAccessRoutes{Tunnel: tunnels.Handle, Sessions: remoteSvc}, log)
	if cfg.Role.ServesTunnels() && remoteSvc.Enabled() {
		go remoteSvc.Run(sweeperCtx)
	}

	// Slice 3.1 — sweep stuck in_progress commands across all tenants.
	// sweeperCtx / stopSweeper were declared earlier (before executor
	// construction); reused here for the sweeper's own goroutine.
	sweeper := commands.NewSweeper(
		store.AdminPool(),
		cfg.CommandSweepInterval,
		cfg.CommandStaleAfter,
		cfg.CommandMaxClaims,
		cfg.CommandPendingExpireAfter,
		log,
	)
	if background {
		go sweeper.Run(sweeperCtx)
	}

	// Portal session housekeeping — deletes user_sessions rows that have
	// been non-functional (expired or revoked) for longer than the
	// retention window. Shares sweeperCtx so shutdown stops both loops
	// via the same stopSweeper() call.
	sessionCleaner := sessioncleanup.NewCleaner(
		store.AdminPool(),
		cfg.SessionCleanupInterval,
		cfg.SessionCleanupRetention,
		log,
	)
	if background {
		go sessionCleaner.Run(sweeperCtx)
	}

	// Collector-health watcher — opens collector_offline alerts when a
	// bridge stops phoning home, auto-resolves them when it returns.
	// Uses the same notification dispatcher as device alerts so email /
	// Teams / webhook channels fire without extra wiring.
	collectorWatcher := collectorhealth.NewWatcher(
		store.AdminPool(),
		dispatcher,
		cfg.CollectorHealthInterval,
		cfg.CollectorHealthOfflineAfter,
		log,
	)
	if background {
		go collectorWatcher.Run(sweeperCtx)
	}

	// Poly Lens poller - status and readings of Teams Rooms devices that
	// have no Collector. The alerter opens and clears their alerts.
	var lensAlerts integrations.AlertEvaluator
	if background {
		lensAlerts = integrations.NewAlerter(store.AdminPool(), dispatcher, time.Now, log)
	}
	lensPoller := integrations.NewPoller(store.AdminPool(), cipher, relay, lensAlerts, cfg.IntegrationPollInterval, log)
	if background {
		go lensPoller.Run(sweeperCtx)
	}

	// Nightly Room Readiness scheduler — enacts the customer + per-room
	// schedules by creating nightly_run rows and walking each room
	// through its power-off / power-on state machine. In DRY-RUN mode
	// (Slice 3 default), device commands are logged only, not dispatched.
	// See docs/nightly-lifecycle-spec.md.
	nightlyScheduler := nightly.NewScheduler(
		store.AdminPool(),
		nightly.Config{
			TickInterval:  cfg.NightlyTickInterval,
			GraceWindow:   cfg.NightlyGraceWindow,
			WarmupSeconds: cfg.NightlyWarmupSeconds,
			DryRun:        cfg.NightlyDryRun,
		},
		log,
	)

	// Wire the executor into the scheduler now that both are
	// constructed. The executor itself was created earlier (before the
	// portal handler init) so the portal's run-now endpoint has a
	// reference to it.
	nightlyScheduler.SetExecutor(nightlyExecutor)
	nightlyScheduler.SetDispatcher(dispatcher)
	if background {
		go nightlyScheduler.Run(sweeperCtx)
	}

	// Kick off the nightly digest sender goroutine — the sender itself
	// was constructed earlier (main.go, right after the notify
	// dispatcher) so the portal handler could take a reference.
	if background {
		go nightlyDigest.Run(sweeperCtx)
	}

	// ServiceNow ticket sync — resolves incidents whose alert has cleared
	// and retries incident opens that failed.
	if background {
		go dispatcher.RunTicketSync(sweeperCtx, time.Minute)
	}

	go func() {
		log.Info("cloud ingest listening", "addr", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Error("server", "error", err)
			os.Exit(1)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop

	stopSweeper()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	log.Info("shutdown complete")
}


// staticTokenAllowed reports whether the static POC_PORTAL_TOKEN bearer is
// accepted: only when the PoC bootstrap is on and a token is configured.
func staticTokenAllowed(cfg config.Config) bool {
	return cfg.BootstrapPoC && cfg.PoCPortalToken != ""
}

// withStaticResolver appends the static-token resolver to rs when allowed.
func withStaticResolver(rs []portalauth.Resolver, cfg config.Config) []portalauth.Resolver {
	if staticTokenAllowed(cfg) {
		rs = append(rs, portalauth.NewStaticResolver(cfg.PoCPortalToken, cfg.PoCPortalCustomerID, cfg.PoCPortalRole))
	}
	return rs
}
