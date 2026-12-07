// Package cloudpull is the bridge's config-pull loop. The cloud is the source
// of truth for per-device protocol configuration; this poller fetches the
// device set on a slow tick (device_sync_interval, default 5 min) and hands it
// to the hub for reconciliation.
//
// On first run the cloud's set for this collector is empty. To avoid the
// chicken-and-egg, the bridge seeds its locally-loaded YAML up to the cloud
// once and then transitions to cloud-as-source-of-truth. The seed PUT is
// idempotent on the cloud side: subsequent calls 409 once the collector has
// devices, so a returning bridge can't overwrite portal-side edits.
//
// Lives outside the cloud package because it needs to dispatch through the
// hub, and hub already imports cloud — putting it in cloud would create an
// import cycle. Mirrors the cloudpoll package shape.
package cloudpull

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"github.com/dloomes/av-bridge/internal/cloudtls"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/dloomes/av-bridge/internal/config"
	"github.com/dloomes/av-bridge/internal/hostinfo"
	"github.com/dloomes/av-bridge/internal/hub"
)

// Subscription is the wire-side mirror of config.SubscriptionSpec. Duplicated
// (rather than imported) because the cloud's JSON shape is independent of the
// bridge's YAML shape — keeps both sides free to evolve without churning the
// other.
type Subscription struct {
	Tag       string `json:"tag"`
	Attribute string `json:"attribute"`
	Channel   int    `json:"channel"`
	Label     string `json:"label"`
	Rate      int    `json:"rate,omitempty"`
	// Mode: "" or "subscribe" = push (adapter registers on Connect);
	// "poll" = adapter queries this block on every Poll() cycle.
	Mode string `json:"mode,omitempty"`
}

// wireDevice mirrors bridgecfg.Device on the cloud side. Conversion to/from
// config.DeviceConfig is explicit because PollRate is time.Duration locally
// and seconds-as-int on the wire.
type wireDevice struct {
	ID            string            `json:"id"`
	Name          string            `json:"name,omitempty"`
	Type          string            `json:"type,omitempty"`
	Protocol      string            `json:"protocol,omitempty"`
	Address       string            `json:"address,omitempty"`
	BaudRate      int               `json:"baud_rate,omitempty"`
	Username      string            `json:"username,omitempty"`
	Password      string            `json:"password,omitempty"`
	PollRate      int               `json:"poll_rate_seconds,omitempty"`
	Commands      map[string]string `json:"commands,omitempty"`
	Tags          map[string]string `json:"tags,omitempty"`
	Subscriptions []Subscription    `json:"subscriptions,omitempty"`
	ConfigStamp   string            `json:"config_stamp,omitempty"`
}

func (w wireDevice) toConfig() config.DeviceConfig {
	// Preserve nil-vs-empty distinction so reflect.DeepEqual matches the
	// YAML-loaded local config, which leaves absent slices nil rather than
	// allocating an empty one.
	var subs []config.SubscriptionSpec
	if len(w.Subscriptions) > 0 {
		subs = make([]config.SubscriptionSpec, len(w.Subscriptions))
		for i, s := range w.Subscriptions {
			subs[i] = config.SubscriptionSpec{
				Tag: s.Tag, Attribute: s.Attribute, Channel: s.Channel,
				Label: s.Label, Rate: s.Rate, Mode: s.Mode,
			}
		}
	}
	return config.DeviceConfig{
		ID:            w.ID,
		Name:          w.Name,
		Type:          w.Type,
		Protocol:      w.Protocol,
		Address:       w.Address,
		BaudRate:      w.BaudRate,
		Username:      w.Username,
		Password:      w.Password,
		PollRate:      time.Duration(w.PollRate) * time.Second,
		Commands:      w.Commands,
		Tags:          w.Tags,
		Subscriptions: subs,
		ConfigStamp:   w.ConfigStamp,
	}
}

func fromConfig(c config.DeviceConfig) wireDevice {
	var subs []Subscription
	if len(c.Subscriptions) > 0 {
		subs = make([]Subscription, len(c.Subscriptions))
		for i, s := range c.Subscriptions {
			subs[i] = Subscription{
				Tag: s.Tag, Attribute: s.Attribute, Channel: s.Channel,
				Label: s.Label, Rate: s.Rate, Mode: s.Mode,
			}
		}
	}
	return wireDevice{
		ID:            c.ID,
		Name:          c.Name,
		Type:          c.Type,
		Protocol:      c.Protocol,
		Address:       c.Address,
		BaudRate:      c.BaudRate,
		Username:      c.Username,
		Password:      c.Password,
		PollRate:      int(c.PollRate.Seconds()),
		Commands:      c.Commands,
		Tags:          c.Tags,
		Subscriptions: subs,
	}
}

type getResp struct {
	Devices []wireDevice `json:"devices"`
	// HA: the collector is in a warm-standby group. It then never starts
	// on a cached device list — it waits for the cloud's lease.
	HA bool `json:"ha,omitempty"`
	// AllowedProtocols is the customer's adapter library: the protocols
	// this Collector may run. Absent (or null, from a cloud that predates
	// the library) allows every protocol; an empty list allows none.
	AllowedProtocols *[]string `json:"allowed_protocols"`
}

type putReq struct {
	CollectorID string       `json:"collector_id"`
	Devices     []wireDevice `json:"devices"`
}

// Poller fetches the device set from the cloud on a tick and reconciles the
// hub. Disabled (no-op Run) when portal_api or hmac_secret are unset — same
// gating posture as the command poller.
//
// version and buildTime piggy-back on the config-pull request body so the
// cloud can refresh the collector's reported version even for silent
// collectors (no devices → no /ingest push). Empty strings are safe.
type Poller struct {
	cfg         config.CloudConfig
	interval    time.Duration
	collectorID string
	version     string
	buildTime   string
	hub         *hub.Hub
	http        *http.Client
	baseURL     string
	seeded      bool // first-run seed only runs once
	// cachePath is where each successful pull is cached for restarts
	// without cloud access (see cache.go). Empty disables the cache.
	cachePath string
	// resync is signalled when the cloud says this collector's device set
	// changed (the command long-poll's resync flag). Buffered 1 so
	// repeated signals coalesce into one pull.
	resync chan struct{}
	// serving, when set, must be true for a pulled device list to be
	// applied (see internal/ha): stops an in-flight pull from undoing a
	// standby or fenced state.
	serving func() bool
}

// SetServingGate installs the warm-standby gate. Set before Run.
func (p *Poller) SetServingGate(fn func() bool) {
	p.serving = fn
}

func NewPoller(cloudCfg config.CloudConfig, interval time.Duration, collectorID, version, buildTime, cachePath string, h *hub.Hub) *Poller {
	base := strings.TrimRight(cloudCfg.PortalAPI, "/")
	transport := &http.Transport{
		Proxy:           http.ProxyFromEnvironment, // HTTPS_PROXY / NO_PROXY
		TLSClientConfig: cloudtls.MustConfig(cloudCfg.CAFile),
	}
	return &Poller{
		cfg:         cloudCfg,
		interval:    interval,
		collectorID: collectorID,
		version:     version,
		buildTime:   buildTime,
		hub:         h,
		baseURL:     base,
		http:        &http.Client{Timeout: 30 * time.Second, Transport: transport},
		cachePath:   cachePath,
		resync:      make(chan struct{}, 1),
	}
}

// Trigger asks for a pull now rather than on the next tick. Non-blocking
// and safe to call from any goroutine.
func (p *Poller) Trigger() {
	select {
	case p.resync <- struct{}{}:
	default:
	}
}

// MarkSeeded records that the cloud already owns this collector's device
// set — used at startup when the hub was primed from the device cache, so
// the first pull never seeds local YAML over it.
func (p *Poller) MarkSeeded() {
	p.seeded = true
}

// Run blocks until ctx is cancelled. Does an initial sync immediately, then
// ticks on the configured interval.
func (p *Poller) Run(ctx context.Context) {
	if p.baseURL == "" || p.cfg.HMACSecret == "" {
		slog.Warn("config puller disabled (cloud.portal_api or cloud.hmac_secret missing)")
		return
	}
	if p.interval <= 0 {
		p.interval = 5 * time.Minute
	}
	slog.Info("config puller started",
		"interval", p.interval, "base_url", p.baseURL, "collector_id", p.collectorID)

	p.syncOnce(ctx)

	t := time.NewTicker(p.interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			p.syncOnce(ctx)
		case <-p.resync:
			slog.Info("config resync requested by cloud")
			p.syncOnce(ctx)
		}
	}
}

func (p *Poller) syncOnce(ctx context.Context) {
	resp, err := p.fetch(ctx)
	if err != nil {
		slog.Warn("config fetch failed", "error", err)
		return
	}
	devices := resp.Devices
	// The adapter library applies to whatever runs next, including local
	// devices left running after a seed below.
	p.hub.SetAllowedProtocols(resp.AllowedProtocols)
	if p.cachePath != "" {
		if err := saveCache(p.cachePath, p.cfg.HMACSecret, devices, resp.HA, resp.AllowedProtocols); err != nil {
			slog.Warn("device cache write failed", "path", p.cachePath, "error", err)
		}
	}
	if resp.HA {
		// In a group the cloud owns the device set outright: never seed,
		// and only apply the list while this machine is serving.
		p.seeded = true
		if p.serving != nil && !p.serving() && len(devices) > 0 {
			slog.Info("config pull ignored: this collector is on standby")
			return
		}
	}

	if len(devices) == 0 && !p.seeded {
		local := p.hub.LocalDeviceConfigs()
		if len(local) > 0 {
			if err := p.seed(ctx, local); err != nil {
				slog.Warn("config seed failed", "error", err)
				return
			}
			slog.Info("config seeded to cloud from local YAML", "count", len(local))
			p.seeded = true
			// Re-check the running devices against the adapter library
			// (only devices whose allowed state changed restart).
			p.hub.Reconcile(local)
			// The just-seeded devices are already running locally from YAML — no
			// reconcile needed this tick. Next tick will fetch them back and the
			// diff will be a no-op.
			return
		}
		// Neither cloud nor local has devices — nothing to do.
		return
	}

	// Any non-empty cloud response is authoritative. Mark seeded so a later
	// transient-empty response doesn't re-seed and overwrite portal edits.
	if len(devices) > 0 {
		p.seeded = true
	}

	cfgs := make([]config.DeviceConfig, len(devices))
	for i, d := range devices {
		cfgs[i] = d.toConfig()
	}
	p.hub.Reconcile(cfgs)
}

func (p *Poller) fetch(ctx context.Context) (getResp, error) {
	body, _ := json.Marshal(map[string]any{
		"collector_id":      p.collectorID,
		"bridge_version":    p.version,
		"bridge_build_time": p.buildTime,
		"bridge_os":         hostinfo.OS(),
	})
	resp, err := p.signedRequest(ctx, http.MethodPost, "/bridge/config", body)
	if err != nil {
		return getResp{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return getResp{}, fmt.Errorf("fetch status %d: %s", resp.StatusCode, string(b))
	}
	var out getResp
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return getResp{}, fmt.Errorf("decode: %w", err)
	}
	return out, nil
}

func (p *Poller) seed(ctx context.Context, local []config.DeviceConfig) error {
	wire := make([]wireDevice, len(local))
	for i, c := range local {
		wire[i] = fromConfig(c)
	}
	body, _ := json.Marshal(putReq{CollectorID: p.collectorID, Devices: wire})
	resp, err := p.signedRequest(ctx, http.MethodPut, "/bridge/config", body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		// Cloud already has devices for this collector — portal edits exist.
		// Treat this as "seeded" so we stop trying.
		slog.Info("config seed skipped: cloud already has devices for this collector")
		return nil
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("seed status %d: %s", resp.StatusCode, string(b))
	}
	return nil
}

func (p *Poller) signedRequest(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	mac := hmac.New(sha256.New, []byte(p.cfg.HMACSecret))
	mac.Write(body)
	req.Header.Set("X-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	return p.http.Do(req)
}
