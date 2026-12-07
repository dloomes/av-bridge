package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/kardianos/service"

	"github.com/dloomes/av-bridge/internal/api"
	"github.com/dloomes/av-bridge/internal/cloud"
	"github.com/dloomes/av-bridge/internal/cloud/lens"
	"github.com/dloomes/av-bridge/internal/cloudpoll"
	"github.com/dloomes/av-bridge/internal/cloudpull"
	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/ha"
	"github.com/dloomes/av-bridge/internal/hub"
	"github.com/dloomes/av-bridge/internal/logship"
	"github.com/dloomes/av-bridge/internal/store"
	"github.com/dloomes/av-bridge/internal/tunnel"
	"github.com/dloomes/av-bridge/internal/update"
)

func notifySystemd(state string) {
	socketPath := os.Getenv("NOTIFY_SOCKET")
	if socketPath == "" {
		return
	}
	conn, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: socketPath, Net: "unixgram"})
	if err != nil {
		return
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(state))
}

// version + buildTime are stamped in via -ldflags at build time. Empty
// defaults are deliberate: an unstamped local `go build` leaves
// buildTime blank, which the cloud's collector-touch UPDATEs treat as
// NULL (see internal/db/db.go). Anything non-empty is expected to be
// a real RFC3339 timestamp — the Dockerfile captures one at build
// time when a --build-arg BRIDGE_BUILD_TIME=... isn't supplied.
var (
	version   = "dev"
	buildTime = ""
)

// defaultConfigPath returns the platform-appropriate config path when the
// user hasn't overridden it. Linux keeps its historical /etc location so
// deployed collectors don't shift under us. Windows defaults to a
// ProgramData path — the standard "shared per-machine app state" location
// that the Windows Service (LocalSystem) can read even without a user
// profile. macOS is a distant third but included for parity with the
// service library.
func defaultConfigPath() string {
	switch runtime.GOOS {
	case "windows":
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "av-bridge", "config.yaml")
	case "darwin":
		return "/Library/Application Support/av-bridge/config.yaml"
	default:
		return "/etc/av-bridge/config.yaml"
	}
}

func main() {
	configPath := flag.String("config", defaultConfigPath(), "path to config file")
	envPath := flag.String("env", "", "path to env file (KEY=VALUE format); if empty, looks for poc.env or .env next to the config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	validate := flag.Bool("validate", false, "validate config and exit (0 if valid, 1 if not)")
	// -service <cmd> plumbs the binary into kardianos/service. Empty (the
	// default) means "run in the foreground the way the bridge always
	// has" — safe for existing systemd units and docker containers that
	// invoke the binary directly. Recognised values:
	//   install / uninstall — register/deregister the service with the OS
	//   start / stop / restart — talk to an installed service
	//   status              — print current service state
	//   run                 — used by the OS service host to drive the
	//                         program; not typically invoked by hand
	svcCmd := flag.String("service", "", "control the OS service: install|uninstall|start|stop|restart|status|run")
	flag.Parse()

	if *showVersion {
		if buildTime != "" {
			fmt.Printf("av-bridge version %s (built %s)\n", version, buildTime)
		} else {
			fmt.Printf("av-bridge version %s\n", version)
		}
		return
	}

	slog.SetDefault(newLogger(slog.LevelInfo, *configPath))

	// The kardianos/service library wants the Program interface hooked
	// up before we've done any config work — install/uninstall don't
	// need a valid config to run, and Start/Stop are async callbacks
	// that shouldn't block the service host. Program.run does the real
	// startup once Start is invoked by the platform service manager.
	prog := &program{
		configPath: *configPath,
		envPath:    *envPath,
		validate:   *validate,
	}

	svcConfig := &service.Config{
		Name:        "av-bridge",
		DisplayName: "M.A.R.C.U.S. Collector",
		Description: "Monitors AV devices on this network and reports to M.A.R.C.U.S. Cloud.",
		// -config and -env flags forwarded to the service host invocation
		// so an admin who installed from a non-default location doesn't
		// have to hand-edit the service definition afterwards.
		Arguments: buildServiceArgs(*configPath, *envPath),
	}

	s, err := service.New(prog, svcConfig)
	if err != nil {
		slog.Error("service init failed", "error", err)
		os.Exit(1)
	}
	prog.svc = s

	// Explicit sub-command from -service takes precedence over the
	// "am I running inside a service host?" auto-detect below. This lets
	// an installer script drive install/start deterministically without
	// worrying about which platform detection kicks in.
	if *svcCmd != "" {
		if *svcCmd == "run" {
			// "run" bypasses the platform-detect and unconditionally
			// launches the service loop — handy for foreground debugging
			// on Windows where interactive-vs-service detection has
			// historically been flaky.
			if err := s.Run(); err != nil {
				slog.Error("service run failed", "error", err)
				os.Exit(1)
			}
			return
		}
		if err := service.Control(s, *svcCmd); err != nil {
			slog.Error("service control failed", "command", *svcCmd, "error", err)
			os.Exit(1)
		}
		fmt.Printf("service %s: ok\n", *svcCmd)
		return
	}

	// No sub-command: hand off to the service library which:
	//   - when running under an OS service host (Windows Service, systemd
	//     with Type=notify, launchd), invokes Program.Start / Program.Stop
	//     via IPC callbacks; the platform owns the process lifecycle.
	//   - when running interactively (developer terminal, docker), calls
	//     Program.Start once and then blocks in a signal loop, cleaning
	//     up with Program.Stop on SIGINT/SIGTERM.
	// Either way Start returns fast — the real work happens in run().
	if err := s.Run(); err != nil {
		slog.Error("service run failed", "error", err)
		os.Exit(1)
	}
}

// buildServiceArgs builds the argument list that gets baked into the
// service registration. Only non-default values are forwarded so the
// Windows Service Manager / systemd unit stays readable.
func buildServiceArgs(configPath, envPath string) []string {
	args := []string{}
	if configPath != "" && configPath != defaultConfigPath() {
		args = append(args, "-config", configPath)
	}
	if envPath != "" {
		args = append(args, "-env", envPath)
	}
	return args
}

// program is the kardianos/service.Interface implementation. Start /
// Stop are the two hooks the service host calls; both must return
// quickly (Windows Service Manager gives Start ~30s before killing the
// process on timeout, and Stop needs to return before the service host
// kills us anyway).
type program struct {
	configPath string
	envPath    string
	validate   bool

	svc service.Service

	// The run loop owns its own context so Stop can cancel it. mu guards
	// cancel / stopped for the case where the service host calls Stop
	// before Start's goroutine has fully assigned them.
	mu       sync.Mutex
	cancel   context.CancelFunc
	stopped  chan struct{}
}

// Start returns immediately — long-running work goes into a goroutine.
// The service host treats a slow Start as a failure and kills the
// process, so anything that could block (config load, hub start) has to
// happen off this critical path.
func (p *program) Start(_ service.Service) error {
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})

	p.mu.Lock()
	p.cancel = cancel
	p.stopped = stopped
	p.mu.Unlock()

	go func() {
		defer close(stopped)
		err := p.run(ctx)
		if errors.Is(err, errRestartForUpdate) {
			// Exit non-zero so the service manager restarts us on the new
			// binary: systemd via Restart=on-failure, Windows via the
			// service recovery actions set in ensureServiceRecovery.
			slog.Info("exiting to restart on the updated binary")
			os.Exit(updateRestartExitCode)
		}
		if err != nil {
			slog.Error("run failed", "error", err)
			// On a fatal error we cancel our own context so Stop-side
			// callers know we're done. The service host will notice the
			// process exit and restart per its RestartPolicy.
			p.mu.Lock()
			if p.cancel != nil {
				p.cancel()
			}
			p.mu.Unlock()
		}
	}()
	return nil
}

// Stop cancels the run loop and waits for it to drain. Bounded wait so
// a hung shutdown doesn't outlast the OS service host's kill timer.
func (p *program) Stop(_ service.Service) error {
	p.mu.Lock()
	cancel := p.cancel
	stopped := p.stopped
	p.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if stopped == nil {
		return nil
	}
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		return errors.New("timed out waiting for bridge to stop")
	}
	return nil
}

// errRestartForUpdate is returned by run after a clean shutdown that was
// requested by the self-updater.
var errRestartForUpdate = errors.New("restart for update")

// updateRestartExitCode is deliberately non-zero: Restart=on-failure and
// Windows recovery actions only restart a process that exits abnormally.
const updateRestartExitCode = 3

// run is the body of the old main() — everything from config load
// through the signal loop. Broken out so Program.Start can drive it via
// a background context, and so foreground signal handling composes
// cleanly with service-host lifecycle callbacks.
func (p *program) run(ctx context.Context) error {
	resolvedEnv := p.envPath
	if resolvedEnv == "" {
		dir := filepath.Dir(p.configPath)
		for _, candidate := range []string{
			filepath.Join(dir, "poc.env"),
			filepath.Join(dir, ".env"),
		} {
			if _, statErr := os.Stat(candidate); statErr == nil {
				resolvedEnv = candidate
				break
			}
		}
	}
	if resolvedEnv != "" {
		if err := config.LoadEnvFile(resolvedEnv); err != nil {
			return fmt.Errorf("load env file %s: %w", resolvedEnv, err)
		}
		slog.Info("loaded env file", "path", resolvedEnv)
	}

	cfg, err := config.Load(p.configPath)
	if err != nil {
		if p.validate {
			fmt.Fprintf(os.Stderr, "config invalid: %v\n", err)
			os.Exit(1)
		}
		return fmt.Errorf("load config %s: %w", p.configPath, err)
	}

	if p.validate {
		fmt.Println("config valid")
		os.Exit(0)
	}

	var lvl slog.Level
	switch strings.ToLower(cfg.Hub.LogLevel) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn", "warning":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	slog.SetDefault(newLogger(lvl, p.configPath))

	st, err := store.New(cfg.Hub.StorePath)
	if err != nil {
		return fmt.Errorf("open state store %s: %w", cfg.Hub.StorePath, err)
	}
	go st.Run(ctx)

	cloudClient := cloud.NewClient(cfg.Cloud, cfg.Hub.CollectorID, cfg.Hub.SiteID, version, buildTime)

	var lensClient *lens.Client
	if cfg.Lens.Enabled {
		if cfg.Lens.ClientID == "" || cfg.Lens.ClientSecret == "" {
			return errors.New("lens enabled but client_id or client_secret missing")
		}
		lensClient = lens.NewClient(cfg.Lens.ClientID, cfg.Lens.ClientSecret)
		slog.Info("lens enrichment enabled")

		go func() {
			schemaCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			schema, err := lensClient.Introspect(schemaCtx)
			if err != nil {
				slog.Warn("lens introspection failed — schema discovery skipped", "error", err)
			} else {
				slog.Info("lens schema discovered", "schema", schema)
			}

			total, sample, sErr := lensClient.SampleDevices(schemaCtx, 10)
			if sErr != nil {
				slog.Warn("lens sample query failed", "error", sErr)
				return
			}
			slog.Info("lens visible devices", "total", total, "first_n", sample)
		}()
	}

	// Prefer the device set last pulled from the cloud over local YAML, so
	// a restart while the cloud is unreachable keeps polling the right
	// devices. An empty cached set is ignored: it can't be told apart from
	// "never seeded", and seeding from YAML must still work.
	deviceCachePath := filepath.Join(filepath.Dir(cfg.Hub.StorePath), "devices-cache.bin")
	primedFromCache := false
	var cachedAllowed *[]string
	if cached, ok, err := cloudpull.LoadCacheWithAllowed(deviceCachePath, cfg.Cloud.HMACSecret); err != nil {
		slog.Warn("device cache ignored", "path", deviceCachePath, "error", err)
	} else if ok {
		// The adapter library from the last pull, so a restart without the
		// cloud doesn't start adapters the customer hasn't got (even when
		// the cached device set is empty and the YAML is used).
		cachedAllowed = cached.AllowedProtocols
		if len(cached.Devices) > 0 {
			cfg.Devices = cached.Devices
			primedFromCache = true
			slog.Info("devices loaded from cache of last cloud pull", "count", len(cached.Devices))
		}
	}

	h := hub.New(cfg, cloudClient, lensClient, st)
	h.SetAllowedProtocols(cachedAllowed)

	authCfg := api.AuthConfig{
		Enabled:    cfg.API.Auth.Enabled,
		APIKeys:    cfg.API.Auth.APIKeys,
		HMACSecret: cfg.API.Auth.HMACSecret,
	}
	apiServer := api.New(cfg.Hub.ListenAddr, h, cloudClient, authCfg)
	h.SetEventBroadcaster(apiServer)

	if err := h.Start(ctx); err != nil {
		return fmt.Errorf("hub start: %w", err)
	}

	cfgPuller := cloudpull.NewPoller(cfg.Cloud, cfg.Hub.DeviceSyncInterval, cfg.Hub.CollectorID, version, buildTime, deviceCachePath, h)
	if primedFromCache {
		cfgPuller.MarkSeeded()
	}
	go cfgPuller.Run(ctx)

	cmdPoller := cloudpoll.NewPoller(cfg.Cloud, cfg.Hub.CollectorID, h)
	cmdPoller.OnResync(cfgPuller.Trigger)

	// Warm standby: the cloud's role on each poll decides whether this
	// machine polls devices; the controller fences if contact is lost.
	haCtl := ha.New(h, cfgPuller.Trigger)
	cfgPuller.SetServingGate(haCtl.Serving)
	cmdPoller.OnRole(haCtl.Observe)
	go haCtl.Run(ctx)

	// Self-update. The updater asks for a restart by closing restartCh;
	// the shutdown below then runs normally (flushing telemetry to the
	// spool) before the process exits for the service manager to restart.
	restartCh := make(chan struct{})
	var restartOnce sync.Once
	asService := !service.Interactive()
	if asService {
		ensureServiceRecovery()
	}
	exePath, _ := os.Executable()
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	updater := update.New(update.Config{
		Version:    version,
		ExePath:    exePath,
		StateDir:   filepath.Dir(cfg.Hub.StorePath),
		ConfigPath: p.configPath,
		EnvPath:    resolvedEnv,
		CloudBase:  cfg.Cloud.PortalAPI,
		CAFile:     cfg.Cloud.CAFile,
		Service:    asService,
	}, cmdPoller.ReportUpdate, func() { restartOnce.Do(func() { close(restartCh) }) })
	watch := updater.Startup(ctx)
	cmdPoller.EnableUpdates(version, updater.Capability,
		func(inst update.Instruction) { go updater.Apply(ctx, inst) },
		func() {
			if watch != nil {
				watch.Healthy()
			}
		})
	go cmdPoller.Run(ctx)

	// Remote access: an outbound tunnel the cloud uses to reach this
	// collector's devices' web interfaces from the portal.
	if cfg.Cloud.PortalAPI != "" && cfg.Cloud.HMACSecret != "" {
		go tunnel.New(cfg.Cloud.PortalAPI, cfg.Hub.CollectorID, cfg.Cloud.HMACSecret,
			cfg.Cloud.CAFile, h).Run(ctx)
	}

	go func() {
		var serverErr error
		if cfg.API.TLS.Enabled {
			serverErr = apiServer.StartTLS(cfg.API.TLS.CertFile, cfg.API.TLS.KeyFile)
		} else {
			serverErr = apiServer.Start()
		}
		if serverErr != nil && serverErr != http.ErrServerClosed {
			slog.Error("API server error", "error", serverErr)
		}
	}()

	slog.Info("av-bridge running",
		"version", version,
		"devices", len(cfg.Devices),
		"listen", apiServer.Addr(),
		"auth_enabled", cfg.API.Auth.Enabled,
		"tls_enabled", cfg.API.TLS.Enabled,
		"store", cfg.Hub.StorePath,
		"cloud_url", cfg.Cloud.WebhookURL,
	)

	notifySystemd("READY=1")

	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				notifySystemd("WATCHDOG=1")
			}
		}
	}()

	// Two shutdown signals compose here:
	//   1. Interactive/foreground:  SIGINT/SIGTERM (Ctrl+C on any OS)
	//   2. Service-host:            ctx.Done() when Program.Stop cancels it
	// Whichever fires first wins; the other becomes a no-op.
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	restarting := false
	select {
	case <-quit:
		slog.Info("shutdown signal received")
	case <-ctx.Done():
		slog.Info("service host requested stop")
	case <-restartCh:
		slog.Info("restarting for update")
		restarting = true
	}
	notifySystemd("STOPPING=1")

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutCancel()
	_ = apiServer.Shutdown(shutCtx)
	h.Stop()
	if err := st.Close(); err != nil {
		slog.Warn("state store final write failed", "error", err)
	}
	slog.Info("av-bridge stopped cleanly", "version", version)
	if restarting {
		return errRestartForUpdate
	}
	return nil
}

var (
	logFileOnce sync.Once
	logFile     io.Writer
)

// newLogger writes JSON logs to stdout at level and copies Info and above
// to logship.Default, which the cloud client sends with each push. On
// Windows it also writes logs/av-bridge.log next to the config (10 MB,
// five old files kept), because a Windows service's stdout goes nowhere.
func newLogger(level slog.Level, configPath string) *slog.Logger {
	var out io.Writer = os.Stdout
	if runtime.GOOS == "windows" {
		logFileOnce.Do(func() {
			path := filepath.Join(filepath.Dir(configPath), "logs", "av-bridge.log")
			if f, err := logship.OpenRotatingFile(path, 10<<20, 5); err == nil {
				logFile = f
			} else {
				fmt.Fprintf(os.Stderr, "log file %s: %v\n", path, err)
			}
		})
		if logFile != nil {
			// File first: as a service, writing to stdout can fail, and
			// MultiWriter stops at the first error.
			out = io.MultiWriter(logFile, os.Stdout)
		}
	}
	return slog.New(logship.NewHandler(slog.NewJSONHandler(out, &slog.HandlerOptions{Level: level}), logship.Default))
}
