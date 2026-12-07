package ingest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dloomes/av-bridge-cloud/internal/auth"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/integrations"
	"github.com/dloomes/av-bridge-cloud/internal/notify"
	"github.com/dloomes/av-bridge-cloud/internal/secrets"
	"github.com/dloomes/av-bridge-cloud/internal/wsfanout"
	"github.com/jackc/pgx/v5"
)

const maxBody = 8 << 20 // 8 MiB

// Wire DTOs — redeclared (not imported from the bridge module) so the cloud
// service stays decoupled from device adapters. Field tags must match the
// bridge's cloud.Payload / device.Telemetry / device.Event JSON exactly.

type telemetryDTO struct {
	DeviceID     string            `json:"device_id"`
	DeviceName   string            `json:"device_name"`
	DeviceType   string            `json:"device_type"`
	Location     string            `json:"location"`
	Protocol     string            `json:"protocol"`
	Status       string            `json:"status"`
	Timestamp    time.Time         `json:"timestamp"`
	Metrics      map[string]any    `json:"metrics"`
	LensMetrics  map[string]any    `json:"lens_metrics"`
	Tags         map[string]string `json:"tags"`
	Error        string            `json:"error"`
	// ConfigStamp: the device config's stamp the Collector was running
	// with (bridgecfg Device.ConfigStamp); empty from older Collectors.
	ConfigStamp string `json:"config_stamp"`
	// Capabilities is the adapter's static declaration of what this
	// device supports (power, commands, metrics). Persisted as-is to
	// devices.capabilities so the portal + routine executor can gate
	// authoring + validate targets. Nullable: transport-only adapters
	// omit it; the writer stores NULL and dependent features degrade
	// gracefully ("cannot power-cycle; skip in lifecycle").
	Capabilities json.RawMessage `json:"capabilities,omitempty"`
}

type eventDTO struct {
	DeviceID   string         `json:"device_id"`
	DeviceName string         `json:"device_name"`
	DeviceType string         `json:"device_type"`
	EventType  string         `json:"event_type"`
	Payload    map[string]any `json:"payload"`
	Timestamp  time.Time      `json:"timestamp"`
}

type payloadDTO struct {
	Source      string         `json:"source"`
	Timestamp   time.Time      `json:"timestamp"`
	CollectorID string         `json:"collector_id"`
	SiteID      string         `json:"site_id"`
	// BridgeVersion + BridgeBuildTime + BridgeOS are what the bridge
	// reports about its own binary and host — set from -ldflags at
	// build + runtime detection at startup. Empty on older bridges;
	// MarkCollectorSeen preserves prior values when empty.
	BridgeVersion   string         `json:"bridge_version,omitempty"`
	BridgeBuildTime string         `json:"bridge_build_time,omitempty"`
	BridgeOS        string         `json:"bridge_os,omitempty"`
	Telemetry       []telemetryDTO `json:"telemetry"`
	Events          []eventDTO     `json:"events"`
	// Logs: the Collector's own log since its last push (bridge v1.0.55+).
	Logs []logDTO `json:"logs"`
}

type logDTO struct {
	TS    time.Time      `json:"ts"`
	Level string         `json:"level"`
	Msg   string         `json:"msg"`
	Attrs map[string]any `json:"attrs"`
}

type Handler struct {
	store      *db.Store
	cipher     secrets.Cipher
	hub        wsfanout.Publisher
	dispatcher *notify.Dispatcher
	log        *slog.Logger
	// teamsAlerts opens and clears the alerts of Teams Rooms a Collector
	// reads (mtr_windows); nil leaves them to nothing (tests, older wiring).
	teamsAlerts integrations.AlertEvaluator
	// teamsAlertsWG tracks evaluations still running after their push was
	// answered (WaitTeamsRoomAlerts, for tests and shutdown).
	teamsAlertsWG sync.WaitGroup
}

// teamsAlertTimeout bounds one push's Teams Room alert evaluation.
const teamsAlertTimeout = 10 * time.Second

// WaitTeamsRoomAlerts waits for Teams Room alert evaluations started by
// earlier pushes to finish.
func (h *Handler) WaitTeamsRoomAlerts() { h.teamsAlertsWG.Wait() }

// NewHandler. hub and dispatcher may be nil — if so, events still persist
// but no live fan-out and no outbound notifications happen. Handler
// degrades gracefully so both side-effects are optional.
func NewHandler(store *db.Store, cipher secrets.Cipher, hub wsfanout.Publisher, dispatcher *notify.Dispatcher, log *slog.Logger) *Handler {
	return &Handler{store: store, cipher: cipher, hub: hub, dispatcher: dispatcher, log: log}
}

// SetTeamsRoomAlerter sets who owns the alerts of Collector Teams Rooms:
// the same evaluator as Poly Lens rooms, so the conditions and holds match.
func (h *Handler) SetTeamsRoomAlerter(a integrations.AlertEvaluator) *Handler {
	h.teamsAlerts = a
	return h
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "could not read body")
		return
	}

	var p payloadDTO
	if err := json.Unmarshal(body, &p); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if p.CollectorID == "" {
		writeErr(w, http.StatusBadRequest, "collector_id is required")
		return
	}

	ctx := r.Context()

	// 1. Privileged lookup (cross-tenant): resolve the collector + its secret.
	col, err := h.store.LookupCollectorByBridgeID(ctx, p.CollectorID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Don't reveal whether the collector exists.
		writeErr(w, http.StatusUnauthorized, "authentication failed")
		return
	} else if err != nil {
		h.log.Error("collector lookup failed", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	secret, err := h.cipher.Decrypt(col.SecretEnc)
	if err != nil {
		h.log.Error("secret decrypt failed", "collector", col.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !auth.VerifySignature(string(secret), r.Header.Get("X-Signature"), body) {
		writeErr(w, http.StatusUnauthorized, "authentication failed")
		return
	}
	if err := h.store.MarkCollectorSeen(ctx, col.ID, p.BridgeVersion, p.BridgeBuildTime, p.BridgeOS); err != nil {
		h.log.Warn("mark collector seen failed", "collector", col.ID, "error", err)
	}

	// 2. Tenant-scoped writes (RLS-enforced as app_tenant).
	// Collect newly-opened alerts so the dispatcher can fan them out to
	// configured channels after the tx commits (don't dispatch on rollback).
	var newAlerts []notify.AlertEvent
	var teamsRooms []teamsRoomState
	// Devices belong to the collector group: a warm standby reports for
	// its primary's devices (see collectorha).
	groupID := col.GroupID()
	err = h.store.WithTenant(ctx, col.CustomerID, func(tx pgx.Tx) error {
		newAlerts = newAlerts[:0]
		teamsRooms = teamsRooms[:0]
		deviceIDs := make(map[string]string, len(p.Telemetry))
		teams := teamsRoomCache{}

		for _, t := range p.Telemetry {
			devID, err := upsertDeviceFromTelemetry(ctx, tx, col.CustomerID, groupID, t)
			if err != nil {
				return err
			}
			// Empty devID = device was soft-deleted in the cloud but the
			// bridge hasn't caught up on its config-pull cycle. Drop the
			// telemetry silently; the bridge will stop sending within ~5 min.
			if devID == "" {
				continue
			}
			deviceIDs[t.DeviceID] = devID
			if err := insertTelemetry(ctx, tx, col.CustomerID, devID, t); err != nil {
				return err
			}
		}

		for _, e := range p.Events {
			devID, ok := deviceIDs[e.DeviceID]
			if !ok {
				var err error
				devID, err = upsertDeviceMinimal(ctx, tx, col.CustomerID, groupID, e.DeviceID, e.DeviceName, e.DeviceType)
				if err != nil {
					return err
				}
				if devID == "" {
					// Same soft-delete case as telemetry above.
					continue
				}
				deviceIDs[e.DeviceID] = devID
			}
			if err := insertEvent(ctx, tx, col.CustomerID, devID, e); err != nil {
				return err
			}
			// A Collector Teams Room's offline alert belongs to the Teams
			// Room alerter (evaluated below from its readings), not to the
			// Collector's device_offline / device_recovered events.
			if alerterOwnsEvent(e.EventType) {
				isTeams, err := teams.is(ctx, tx, devID)
				if err != nil {
					return err
				}
				if isTeams {
					continue
				}
			}
			// Side-effect of an alert event: persist (or update) the alert row
			// in the dedicated alerts table so the portal can show actionable
			// state. Recovery events auto-resolve still-open alerts for the
			// same device. Non-alert events are ignored here.
			outcome, err := handleAlertEvent(ctx, tx, col.CustomerID, devID, e)
			if err != nil {
				return err
			}
			// Events replayed from a bridge's spool after an outage still
			// open/resolve alerts, but don't page anyone hours late.
			if outcome.notifyEvent != nil && !replayedTooLate(e.Timestamp) {
				newAlerts = append(newAlerts, *outcome.notifyEvent)
			}
		}

		if h.teamsAlerts != nil && len(p.Telemetry) > 0 {
			ids := make([]string, 0, len(p.Telemetry))
			for _, t := range p.Telemetry {
				if id, ok := deviceIDs[t.DeviceID]; ok {
					ids = append(ids, id)
				}
			}
			var err error
			if teamsRooms, err = loadTeamsRoomStates(ctx, tx, ids); err != nil {
				return err
			}
		}

		// Logs are the reporting Collector's own (a standby's lines are
		// its own, not its primary's).
		if err := insertCollectorLogs(ctx, tx, col.CustomerID, col.ID, p.Logs); err != nil {
			return err
		}

		_, err := tx.Exec(ctx,
			`UPDATE collectors SET last_seen_at = now(), status = 'online' WHERE id = $1`, col.ID)
		return err
	})
	if err != nil {
		h.log.Error("ingest write failed", "collector", col.ID, "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	// Live fan-out happens after persist so a rolled-back tx never produces
	// phantom WS frames. Loop is cheap when no subscribers — Publish is a
	// read-locked map lookup with an empty result.
	if h.hub != nil {
		for _, e := range p.Events {
			h.hub.Publish(col.CustomerID, wsfanout.Event{
				DeviceID:   e.DeviceID,
				DeviceName: e.DeviceName,
				DeviceType: e.DeviceType,
				EventType:  e.EventType,
				Payload:    e.Payload,
				Timestamp:  e.Timestamp,
			})
		}
	}

	// Outbound notifications — only for alerts that just opened (re-fires of
	// an already-open alert don't notify, per the alertOutcome logic). Each
	// Dispatch call is non-blocking; the dispatcher manages its own
	// goroutines + per-channel timeouts.
	if h.dispatcher != nil {
		for i := range newAlerts {
			h.dispatcher.Dispatch(newAlerts[i])
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"accepted":  true,
		"telemetry": len(p.Telemetry),
		"events":    len(p.Events),
		"logs":      len(p.Logs),
	})

	// Teams Room alerts: evaluated after the commit, and after answering so
	// the push isn't held up, from each room's latest stored readings (the
	// Alerter keeps its own state and notifies itself).
	if len(teamsRooms) > 0 {
		evalCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teamsAlertTimeout)
		h.teamsAlertsWG.Add(1)
		go func() {
			defer h.teamsAlertsWG.Done()
			defer cancel()
			for _, tr := range teamsRooms {
				if err := h.teamsAlerts.Evaluate(evalCtx, col.CustomerID, tr.id, integrations.ReadingsFromMetrics(tr.status, tr.metrics)); err != nil {
					h.log.Warn("teams room alert evaluation failed", "device", tr.id, "error", err)
				}
			}
		}()
	}
}

// replayNotifyCutoff — alert events older than this when they reach the
// cloud (a bridge replaying its spool after an outage) are recorded but
// not sent to notification channels.
const replayNotifyCutoff = 15 * time.Minute

func replayedTooLate(ts time.Time) bool {
	return !ts.IsZero() && time.Since(ts) > replayNotifyCutoff
}

// INSERT ... SELECT so the tombstone gate can veto auto-creating a device
// that was moved off this collector (collector_device_tombstones, written
// by the device move). The gate never blocks a device that exists here —
// the EXISTS arm keeps the ON CONFLICT update path open for it.
// A new device is also only created when its protocol is in the
// customer's adapter library (or it has none: an event-only device, which
// runs no adapter). Existing rows update as before.
//
// latest_status / latest_metrics / last_seen_at only move forward in time:
// telemetry replayed from a bridge's spool, or straggling in from a
// device's previous collector, must not roll the current state back.
const upsertDeviceSQL = `
INSERT INTO devices (customer_id, collector_id, reported_id, name, type, protocol,
                     make, model, serial_number, firmware_version, mac_address, ip_address,
                     tags, latest_status, latest_metrics, last_seen_at, capabilities, last_online_at)
SELECT $1::uuid,$2::uuid,$3::text,$4::text,$5::text,$6::text,$7::text,$8::text,$9::text,$10::text,$11::text,$12::text,
       $13::jsonb,$14::text,$15::jsonb,$16::timestamptz,$17::jsonb,
       CASE WHEN $14::text = 'online' THEN $16::timestamptz END
 WHERE EXISTS (SELECT 1 FROM devices d
                WHERE d.collector_id = $2::uuid AND d.reported_id = $3::text)
    OR (NOT EXISTS (SELECT 1 FROM collector_device_tombstones t
                     WHERE t.collector_id = $2::uuid AND t.reported_id = $3::text)
        -- Adapter library (migration 0085): a Collector may only create a
        -- device whose protocol is enabled for the customer. The Collector's
        -- own refusal to run one is advisory (it's on customer hardware);
        -- this is the cloud-side check. A device with no protocol (first
        -- seen through an event) uses no adapter, so it is still created.
        AND ($6::text IS NULL
             OR EXISTS (SELECT 1 FROM customer_adapters ca
                         WHERE ca.customer_id = $1::uuid AND ca.adapter_id = $6::text)))
ON CONFLICT (collector_id, reported_id) DO UPDATE SET
  -- name and type, like protocol, are the portal's: a Collector keeps
  -- running a renamed device without restarting it, so its telemetry
  -- carries the old name and would undo the rename. The insert path
  -- still sets them for devices first seen through telemetry.
  -- protocol is NOT updated on conflict. It's config, not observation
  -- — the cloud is authoritative for it (portal / /bridge/config PUT
  -- seed). Overwriting it here would revert any protocol change made
  -- via the portal the moment the bridge's next telemetry lands still
  -- using the pre-change adapter. Insert path (line above) still sets
  -- it for brand-new devices created via first-telemetry.
  make             = COALESCE(EXCLUDED.make, devices.make),
  model            = COALESCE(EXCLUDED.model, devices.model),
  serial_number    = COALESCE(EXCLUDED.serial_number, devices.serial_number),
  firmware_version = COALESCE(EXCLUDED.firmware_version, devices.firmware_version),
  mac_address      = COALESCE(EXCLUDED.mac_address, devices.mac_address),
  ip_address       = COALESCE(EXCLUDED.ip_address, devices.ip_address),
  -- tags: the Collector's, which include adapter-discovered ones (Sony,
  -- Aurora), but only from telemetry made with the device's current
  -- settings. After a portal edit, telemetry carrying an older config
  -- stamp (sent late, replayed from a spool, or from a Collector too old
  -- to send one) keeps the portal's tags. Migration 0065.
  tags             = CASE WHEN devices.config_updated_at IS NULL
                            OR NULLIF($18::text, '')::timestamptz >= devices.config_updated_at
                          THEN COALESCE(EXCLUDED.tags, devices.tags)
                          ELSE devices.tags END,
  latest_status    = CASE WHEN devices.last_seen_at IS NULL OR EXCLUDED.last_seen_at IS NULL
                               OR EXCLUDED.last_seen_at >= devices.last_seen_at
                          THEN COALESCE(EXCLUDED.latest_status, devices.latest_status)
                          ELSE devices.latest_status END,
  latest_metrics   = CASE WHEN devices.last_seen_at IS NULL OR EXCLUDED.last_seen_at IS NULL
                               OR EXCLUDED.last_seen_at >= devices.last_seen_at
                          THEN COALESCE(EXCLUDED.latest_metrics, devices.latest_metrics)
                          ELSE devices.latest_metrics END,
  last_seen_at     = GREATEST(EXCLUDED.last_seen_at, devices.last_seen_at),
  -- last_online_at: when the device last answered (online telemetry
  -- only); last_seen_at moves on failed polls too. Migration 0069.
  last_online_at   = GREATEST(EXCLUDED.last_online_at, devices.last_online_at),
  capabilities     = COALESCE(EXCLUDED.capabilities, devices.capabilities)
WHERE devices.deleted_at IS NULL
RETURNING id::text`

// upsertDeviceSQL guards against soft-deleted resurrection via the
// WHERE clause on DO UPDATE. Sequence when a deleted device's bridge
// keeps pushing telemetry:
//   1. INSERT ... ON CONFLICT finds the soft-deleted row (deleted_at
//      IS NOT NULL) → conflict detected, no INSERT.
//   2. DO UPDATE's WHERE evaluates to false → no UPDATE either.
//   3. RETURNING has no rows → QueryRow returns pgx.ErrNoRows.
// The callers translate ErrNoRows to an empty deviceID + no error,
// and the telemetry/event path skips writes for that device. Bridge
// stops sending on the next config-pull (~5 min); until then we
// silently drop.

func upsertDeviceFromTelemetry(ctx context.Context, tx pgx.Tx, customerID, collectorID string, t telemetryDTO) (string, error) {
	var id string
	err := tx.QueryRow(ctx, upsertDeviceSQL,
		customerID,
		collectorID,
		t.DeviceID,
		nilIfEmpty(t.DeviceName),
		nilIfEmpty(t.DeviceType),
		nilIfEmpty(t.Protocol),
		// Tag-supplied make/model take priority (customer can override via YAML/portal),
		// then fall back to what the adapter emits via metrics/lens_metrics. Poly, for
		// example, gets its make/model from Lens (manufacturer + hardware_model) rather
		// than being set as tags on the device row.
		nilIfEmpty(firstNonEmpty(t.Tags["make"], pick(t.LensMetrics, t.Metrics, "manufacturer", "make"))),
		nilIfEmpty(firstNonEmpty(t.Tags["model"], pick(t.LensMetrics, t.Metrics, "hardware_model", "model", "product_model"))),
		nilIfEmpty(pick(t.LensMetrics, t.Metrics, "serial_number", "serial")),
		// software_version covers Poly / Cisco / other vendors that report firmware
		// under a "software" naming; firmware_version and sw_version stay for the
		// tesira / display drivers that use those keys.
		nilIfEmpty(pick(t.Metrics, t.LensMetrics, "firmware_version", "fw_version", "firmware", "sw_version", "software_version", "software_build")),
		nilIfEmpty(pick(t.LensMetrics, t.Metrics, "mac_address", "mac")),
		nilIfEmpty(firstNonEmpty(t.Tags["ip_address"], pick(t.Metrics, t.LensMetrics, "ip_address", "ip"))),
		jsonbStringMap(t.Tags),
		nilIfEmpty(t.Status),
		jsonbMap(t.Metrics),
		nilIfZeroTime(t.Timestamp),
		nilIfEmptyRaw(t.Capabilities),
		t.ConfigStamp,
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		// Soft-deleted device (the WHERE deleted_at IS NULL guard on
		// DO UPDATE skipped the update) or a tombstoned one that moved
		// to another collector. Not an error; caller drops the
		// telemetry silently.
		return "", nil
	}
	return id, err
}

func upsertDeviceMinimal(ctx context.Context, tx pgx.Tx, customerID, collectorID, reportedID, name, typ string) (string, error) {
	var id string
	err := tx.QueryRow(ctx, upsertDeviceSQL,
		customerID, collectorID, reportedID,
		nilIfEmpty(name), nilIfEmpty(typ), nil,
		nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil,
		"", // config stamp: none, and no tags to take
	).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return id, err
}

func insertTelemetry(ctx context.Context, tx pgx.Tx, customerID, deviceID string, t telemetryDTO) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO telemetry (customer_id, device_id, status, metrics, error, ts)
		 VALUES ($1,$2,$3,$4::jsonb,$5,$6)`,
		customerID, deviceID, nilIfEmpty(t.Status), jsonbMap(t.Metrics), nilIfEmpty(t.Error), t.Timestamp)
	return err
}

func insertEvent(ctx context.Context, tx pgx.Tx, customerID, deviceID string, e eventDTO) error {
	_, err := tx.Exec(ctx,
		`INSERT INTO events (customer_id, device_id, event_type, payload, ts)
		 VALUES ($1,$2,$3,$4::jsonb,$5)`,
		customerID, deviceID, nilIfEmpty(e.EventType), jsonbMap(e.Payload), e.Timestamp)
	return err
}

// ---- helpers ----

// Limits on what one push can add, matching the Collector's own (bridge
// internal/logship), so a misbehaving Collector can't flood the table.
const (
	maxLogsPerPush = 5000
	maxLogMsg      = 2000
	maxLogAttrs    = 4096
)

// insertCollectorLogs stores a push's log lines in one statement.
func insertCollectorLogs(ctx context.Context, tx pgx.Tx, customerID, collectorID string, logs []logDTO) error {
	if len(logs) == 0 {
		return nil
	}
	if len(logs) > maxLogsPerPush {
		logs = logs[len(logs)-maxLogsPerPush:]
	}
	now := time.Now().UTC()
	ts := make([]time.Time, len(logs))
	levels := make([]string, len(logs))
	msgs := make([]string, len(logs))
	attrs := make([]any, len(logs))
	for i, l := range logs {
		ts[i] = l.TS
		if ts[i].IsZero() {
			ts[i] = now
		}
		levels[i] = logLevel(l.Level)
		msgs[i] = truncateUTF8(l.Msg, maxLogMsg)
		if len(l.Attrs) > 0 {
			if b, err := json.Marshal(l.Attrs); err == nil && len(b) <= maxLogAttrs {
				attrs[i] = string(b)
			}
		}
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO collector_logs (customer_id, collector_id, ts, level, msg, attrs)
		SELECT $1, $2, l.ts, l.level, l.msg, l.attrs
		  FROM unnest($3::timestamptz[], $4::text[], $5::text[], $6::jsonb[]) AS l(ts, level, msg, attrs)`,
		customerID, collectorID, ts, levels, msgs, attrs)
	return err
}

// logLevel maps slog's level names (which can carry an offset, "WARN+2")
// onto the four the table holds.
func logLevel(s string) string {
	switch {
	case strings.HasPrefix(s, "ERROR"):
		return "ERROR"
	case strings.HasPrefix(s, "WARN"):
		return "WARN"
	case strings.HasPrefix(s, "DEBUG"):
		return "DEBUG"
	default:
		return "INFO"
	}
}

func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[:n]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s + "…"
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nilIfZeroTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}

// nilIfEmptyRaw treats a zero-length or JSON-null RawMessage as SQL
// NULL — otherwise passes the bytes through as-is. Used for the
// capabilities column so transport-only adapters (which don't declare
// capabilities) don't stomp existing values with an empty payload.
func nilIfEmptyRaw(b json.RawMessage) any {
	if len(b) == 0 {
		return nil
	}
	// Trim whitespace-ish payloads and treat literal "null" as nil.
	// Any non-null JSON — including "{}" — passes through so callers
	// can deliberately clear individual capability sub-fields by
	// sending an object with missing keys.
	if string(b) == "null" {
		return nil
	}
	return []byte(b)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// pick returns the first key found across the given maps, stringified.
func pick(primary, secondary map[string]any, keys ...string) string {
	for _, m := range []map[string]any{primary, secondary} {
		for _, k := range keys {
			if v, ok := m[k]; ok && v != nil {
				if s, ok := v.(string); ok {
					return s
				}
				return toString(v)
			}
		}
	}
	return ""
}

func toString(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	s := string(b)
	// strip surrounding quotes for plain scalars
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return s[1 : len(s)-1]
	}
	return s
}

// jsonbMap returns a JSON string for a map (cast ::jsonb in SQL), or nil.
func jsonbMap(m map[string]any) any {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return string(b)
}

func jsonbStringMap(m map[string]string) any {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	return string(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}
