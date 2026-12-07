// Package bridgecfg serves the bridge's config-pull endpoints. The cloud is
// the source of truth for per-device protocol config (address, credentials,
// poll rate, commands, subscriptions). The bridge fetches its device set from
// here on a tick and reconciles its local hub against the response.
//
// On first run the bridge can seed its YAML into the cloud via PUT — accepted
// only when the collector has zero devices, so portal-side edits later
// can't be overwritten by a returning bridge.
package bridgecfg

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/dloomes/av-bridge-cloud/internal/adapterlib"
	"github.com/dloomes/av-bridge-cloud/internal/bridgeauth"
	"github.com/dloomes/av-bridge-cloud/internal/collectorha"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/secrets"
	"github.com/jackc/pgx/v5"
)

// Subscription mirrors the bridge's config.SubscriptionSpec. Duplicated rather
// than imported so the cloud module stays decoupled from the bridge module.
type Subscription struct {
	Tag       string `json:"tag"`
	Attribute string `json:"attribute"`
	Channel   int    `json:"channel"`
	Label     string `json:"label"`
	Rate      int    `json:"rate,omitempty"`
	// Mode: "" or "subscribe" = push notification (adapter registers
	// on Connect); "poll" = adapter queries the block on every Poll().
	// Backwards-compatible — historic rows unmarshal as "".
	Mode string `json:"mode,omitempty"`
}

// Device is the wire shape returned to the bridge. ID is the reported_id the
// bridge already knows (its YAML identifier); the cloud's UUID is hidden from
// the bridge because the bridge dispatches by reported_id today.
type Device struct {
	ID            string            `json:"id"`
	Name          string            `json:"name,omitempty"`
	Type          string            `json:"type,omitempty"`
	Protocol      string            `json:"protocol,omitempty"`
	Address       string            `json:"address,omitempty"`
	BaudRate     int                `json:"baud_rate,omitempty"`
	Username     string             `json:"username,omitempty"`
	Password     string             `json:"password,omitempty"`
	PollRate     int                `json:"poll_rate_seconds,omitempty"`
	Commands     map[string]string  `json:"commands,omitempty"`
	Tags         map[string]string  `json:"tags,omitempty"`
	Subscriptions []Subscription    `json:"subscriptions,omitempty"`
	// ConfigStamp is when the device's tags were last edited in the
	// portal (devices.config_updated_at). The Collector sends it back with
	// the device's telemetry, so ingest can tell readings made with the
	// current tags from older ones.
	ConfigStamp string `json:"config_stamp,omitempty"`
}

// Handler serves both /bridge/config endpoints. Auth + cipher are shared so
// credentials never live in plaintext beyond the response body.
type Handler struct {
	store  *db.Store
	auth   *bridgeauth.Authenticator
	cipher secrets.Cipher
	log    *slog.Logger
	ha     *collectorha.Manager // nil: every collector serves itself
}

// SetHA makes the config pull group-aware (warm standby): only the
// machine holding the group lease receives the devices.
func (h *Handler) SetHA(mgr *collectorha.Manager) {
	h.ha = mgr
}

func NewHandler(store *db.Store, cipher secrets.Cipher, log *slog.Logger) *Handler {
	return &Handler{
		store:  store,
		auth:   bridgeauth.New(store, cipher, log),
		cipher: cipher,
		log:    log,
	}
}

type getReq struct {
	CollectorID     string `json:"collector_id"`
	BridgeVersion   string `json:"bridge_version,omitempty"`
	BridgeBuildTime string `json:"bridge_build_time,omitempty"`
	// BridgeOS is a compact human-readable OS+arch descriptor from the
	// bridge's hostinfo package. Persisted on the collectors row so
	// /collectors can render it — empty on older bridges preserves the
	// existing value.
	BridgeOS string `json:"bridge_os,omitempty"`
}

type getResp struct {
	Devices []Device `json:"devices"`
	// HA is true when the collector is part of a group (warm standby).
	// The bridge then never restarts on a cached device list: it waits for
	// the cloud to confirm it holds the lease.
	HA bool `json:"ha,omitempty"`
	// AllowedProtocols is the customer's adapter library: the device
	// protocols the Collector may run. Always sent, never null: an empty
	// list means none are allowed. (A Collector given no field at all, by
	// an older cloud, allows every protocol.)
	AllowedProtocols []string `json:"allowed_protocols"`
}

// Get returns the current device config for the requesting collector, with
// credentials decrypted inline. POSTed (not GETed) because every bridge call
// signs the request body; an empty body wouldn't authenticate.
func (h *Handler) Get(w http.ResponseWriter, r *http.Request) {
	body, col, ok := h.auth.Authenticate(w, r)
	if !ok {
		return
	}
	// Extract optional bridge_version + bridge_build_time so silent
	// collectors (no devices → no /ingest push) still get their version
	// recorded on every config-pull tick. Best-effort parse: unknown fields
	// or a pre-Tier-1 bridge that omits them are fine.
	var req getReq
	_ = json.Unmarshal(body, &req)

	// Group-aware: a standby serves its primary's devices, and only the
	// machine holding the group lease gets them — the others get an empty
	// set, which makes their bridge stop polling.
	groupID := col.GroupID()
	grouped, serving := false, true
	if h.ha != nil {
		var err error
		grouped, serving, err = h.ha.IsActive(r.Context(), *col)
		if err != nil {
			h.log.Error("config get: lease check failed", "collector", col.ID, "error", err)
			bridgeauth.WriteErr(w, http.StatusInternalServerError, "internal error")
			return
		}
	}

	var (
		devices       []Device
		configVersion int64
		allowed       []string
	)
	err := h.store.WithTenant(r.Context(), col.CustomerID, func(tx pgx.Tx) error {
		// Read the config version BEFORE the device set. A change that
		// commits between the two reads leaves us recording the older
		// version, so /bridge/poll asks for one more (harmless) pull —
		// the other order could record a version whose changes we never
		// served.
		if err := tx.QueryRow(r.Context(),
			`SELECT config_version FROM collectors WHERE id = $1`, groupID,
		).Scan(&configVersion); err != nil {
			return err
		}
		var err error
		if allowed, err = adapterlib.EnabledProtocols(r.Context(), tx); err != nil {
			return err
		}
		if !serving {
			return nil
		}
		rows, err := tx.Query(r.Context(), `
			SELECT COALESCE(reported_id,''), COALESCE(name,''), COALESCE(type,''),
			       COALESCE(protocol,''), COALESCE(address,''),
			       COALESCE(baud_rate, 0),
			       username_enc, password_enc,
			       COALESCE(poll_rate_seconds, 0),
			       commands, tags, subscriptions,
			       COALESCE(to_char(config_updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'), '')
			  FROM devices
			 WHERE collector_id = $1
			   AND deleted_at IS NULL
			 ORDER BY reported_id`,
			groupID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			d := Device{}
			var (
				userEnc, passEnc []byte
				cmds, tags, subs []byte
			)
			if err := rows.Scan(
				&d.ID, &d.Name, &d.Type, &d.Protocol, &d.Address, &d.BaudRate,
				&userEnc, &passEnc, &d.PollRate, &cmds, &tags, &subs, &d.ConfigStamp,
			); err != nil {
				return err
			}
			if d.ID == "" {
				// reported_id null means the bridge never named this device — skip.
				// Could happen for portal-created devices before they propagate.
				continue
			}
			if len(userEnc) > 0 {
				plain, err := h.cipher.Decrypt(userEnc)
				if err != nil {
					return err
				}
				d.Username = string(plain)
			}
			if len(passEnc) > 0 {
				plain, err := h.cipher.Decrypt(passEnc)
				if err != nil {
					return err
				}
				d.Password = string(plain)
			}
			if len(cmds) > 0 {
				_ = json.Unmarshal(cmds, &d.Commands)
			}
			if len(tags) > 0 {
				_ = json.Unmarshal(tags, &d.Tags)
			}
			if len(subs) > 0 {
				_ = json.Unmarshal(subs, &d.Subscriptions)
			}
			devices = append(devices, d)
		}
		return rows.Err()
	})
	if err != nil {
		h.log.Error("config get failed", "collector", col.ID, "error", err)
		bridgeauth.WriteErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if devices == nil {
		devices = []Device{}
	}
	// Record the successful pull so the /collectors page can flag stale
	// config sync — best-effort, don't block the response on failure.
	// Also refreshes bridge_version + bridge_build_time when the bridge
	// supplied them.
	if err := h.store.TouchCollectorConfigPull(r.Context(), col.ID, configVersion, req.BridgeVersion, req.BridgeBuildTime, req.BridgeOS); err != nil {
		h.log.Warn("touch collector config pull failed", "collector", col.ID, "error", err)
	}
	if allowed == nil {
		allowed = []string{}
	}
	bridgeauth.WriteJSON(w, http.StatusOK, getResp{Devices: devices, HA: grouped, AllowedProtocols: allowed})
}

type putReq struct {
	CollectorID string   `json:"collector_id"`
	Devices     []Device `json:"devices"`
}

type putResp struct {
	Inserted int `json:"inserted"`
	// Skipped: devices not seeded because their adapter isn't enabled.
	Skipped int `json:"skipped,omitempty"`
}

// Put seeds the cloud's device set from the bridge's YAML on first run. Only
// accepted when the collector has NEVER been seeded — gated on
// collectors.first_seeded_at, not on current device count. This prevents a
// bridge restart (which resets the in-memory `seeded` flag) from re-seeding
// YAML on top of portal-side deletes.
//
// To re-permit seeding for a collector after intentional reset, an operator
// must clear first_seeded_at explicitly:
//
//	UPDATE collectors SET first_seeded_at = NULL WHERE id = '<uuid>';
func (h *Handler) Put(w http.ResponseWriter, r *http.Request) {
	body, col, ok := h.auth.Authenticate(w, r)
	if !ok {
		return
	}
	var req putReq
	if err := json.Unmarshal(body, &req); err != nil {
		bridgeauth.WriteErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	// A standby never seeds: the group's devices belong to its primary.
	// 409 is what the bridge already treats as "seeded, stop trying".
	if col.StandbyFor != "" {
		bridgeauth.WriteErr(w, http.StatusConflict, "standby collectors don't seed devices")
		return
	}

	var inserted, skipped int
	err := h.store.WithTenant(r.Context(), col.CustomerID, func(tx pgx.Tx) error {
		var alreadySeededAt *string
		if err := tx.QueryRow(r.Context(),
			`SELECT first_seeded_at::text FROM collectors WHERE id = $1`, col.ID,
		).Scan(&alreadySeededAt); err != nil {
			return err
		}
		if alreadySeededAt != nil {
			return errAlreadySeeded
		}

		// Adapter library: only devices whose protocol is enabled for the
		// customer are seeded. The Collector's own refusal to run others is
		// advisory (it's on customer hardware); this is the cloud-side check.
		enabled, err := adapterlib.Enabled(r.Context(), tx)
		if err != nil {
			return err
		}
		for _, d := range req.Devices {
			if d.ID == "" {
				return errMissingID
			}
			if !enabled[d.Protocol] {
				h.log.Warn("config seed: device skipped, adapter not enabled for this customer",
					"collector", col.ID, "device", d.ID, "protocol", d.Protocol)
				skipped++
				continue
			}
			userEnc, err := encryptOptional(h.cipher, d.Username)
			if err != nil {
				return err
			}
			passEnc, err := encryptOptional(h.cipher, d.Password)
			if err != nil {
				return err
			}
			cmds := jsonOrNil(d.Commands)
			tags := jsonOrNil(d.Tags)
			subs := jsonOrNil(d.Subscriptions)

			if _, err := tx.Exec(r.Context(), `
				INSERT INTO devices (
					customer_id, collector_id, reported_id, name, type, protocol,
					address, baud_rate, username_enc, password_enc,
					poll_rate_seconds, commands, tags, subscriptions
				) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12::jsonb, $13::jsonb, $14::jsonb)`,
				col.CustomerID, col.ID, d.ID, nullIfEmpty(d.Name), nullIfEmpty(d.Type), nullIfEmpty(d.Protocol),
				nullIfEmpty(d.Address), nullIfZero(d.BaudRate), userEnc, passEnc,
				nullIfZero(d.PollRate), cmds, tags, subs,
			); err != nil {
				return err
			}
			inserted++
		}
		// Stamp the collector so any subsequent restart-driven seed attempt
		// will be rejected here regardless of how many devices remain.
		if _, err := tx.Exec(r.Context(),
			`UPDATE collectors SET first_seeded_at = now() WHERE id = $1`, col.ID,
		); err != nil {
			return err
		}
		return nil
	})
	switch err {
	case nil:
		bridgeauth.WriteJSON(w, http.StatusCreated, putResp{Inserted: inserted, Skipped: skipped})
	case errAlreadySeeded:
		bridgeauth.WriteErr(w, http.StatusConflict,
			"collector has already been seeded; edit via portal instead")
	case errMissingID:
		bridgeauth.WriteErr(w, http.StatusBadRequest, "each device must have an id")
	default:
		h.log.Error("config put failed", "collector", col.ID, "error", err)
		bridgeauth.WriteErr(w, http.StatusInternalServerError, "internal error")
	}
}

// Sentinel errors so the WithTenant closure can signal back to the HTTP layer
// without losing the error class to fmt.Errorf wrapping.
var (
	errAlreadySeeded = pgErr("already seeded")
	errMissingID     = pgErr("missing id")
)

type pgErr string

func (e pgErr) Error() string { return string(e) }

func encryptOptional(c secrets.Cipher, plain string) ([]byte, error) {
	if plain == "" {
		return nil, nil
	}
	return c.Encrypt([]byte(plain))
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullIfZero(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func jsonOrNil(v any) any {
	switch x := v.(type) {
	case map[string]string:
		if len(x) == 0 {
			return nil
		}
	case []Subscription:
		if len(x) == 0 {
			return nil
		}
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return nil
	}
	return string(b)
}
