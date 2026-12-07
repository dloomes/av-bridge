package portalapi

// Adapter library: each customer's enabled adapters (device protocols and
// cloud integrations). Involve users see every adapter with switches;
// customer users see only what's enabled. Only Involve can switch one on
// or off, and switching off is refused while the adapter is in use.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/adapterlib"
	"github.com/dloomes/av-bridge-cloud/internal/adapters"
	"github.com/dloomes/av-bridge-cloud/internal/audit"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/jackc/pgx/v5"
)

type libraryItem struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Vendor      string   `json:"vendor,omitempty"`
	Kind        string   `json:"kind"` // vendor | transport | probe | integration
	Description string   `json:"description"`
	DeviceTypes []string `json:"device_types"`
	Enabled     bool     `json:"enabled"`
	// InUse is how many of the customer's devices use the adapter.
	InUse int `json:"in_use"`
	// Connected: an integration that is connected (can't be switched off).
	Connected bool `json:"connected,omitempty"`
	// EnabledAt / EnabledBy: Involve users only.
	EnabledAt *time.Time `json:"enabled_at,omitempty"`
	EnabledBy string     `json:"enabled_by,omitempty"`
}

type libraryOut struct {
	CanManage bool          `json:"can_manage"`
	Items     []libraryItem `json:"items"`
}

type libraryState struct {
	enabled   map[string]bool
	at        map[string]time.Time
	by        map[string]string
	inUse     map[string]int
	connected map[string]bool
}

// loadLibraryState reads the customer's library, how many devices use each
// adapter, and which integrations are connected.
func loadLibraryState(ctx context.Context, tx pgx.Tx) (libraryState, error) {
	st := libraryState{enabled: map[string]bool{}, at: map[string]time.Time{}, by: map[string]string{},
		inUse: map[string]int{}, connected: map[string]bool{}}
	rows, err := tx.Query(ctx, `SELECT adapter_id, enabled_at, COALESCE(enabled_by, '') FROM customer_adapters`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var id, by string
		var at time.Time
		if err := rows.Scan(&id, &at, &by); err != nil {
			rows.Close()
			return st, err
		}
		st.enabled[id], st.at[id], st.by[id] = true, at, by
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	// A Collector device uses its protocol; an integration device uses its
	// source.
	rows, err = tx.Query(ctx, `
		SELECT CASE WHEN source = 'collector' THEN protocol ELSE source END AS adapter, count(*)::int
		  FROM devices
		 WHERE deleted_at IS NULL
		   AND (source <> 'collector' OR (protocol IS NOT NULL AND protocol <> ''))
		 GROUP BY 1`)
	if err != nil {
		return st, err
	}
	for rows.Next() {
		var id string
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			rows.Close()
			return st, err
		}
		st.inUse[id] = n
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return st, err
	}
	ints, _, err := db.ListIntegrations(ctx, tx)
	if err != nil {
		return st, err
	}
	for i := range ints {
		if integrationConnected(&ints[i]) {
			st.connected[ints[i].Provider] = true
		}
	}
	return st, nil
}

// GetAdapterLibrary — GET /api/v1/adapter-library
func (h *Handler) GetAdapterLibrary(w http.ResponseWriter, r *http.Request) {
	p, _ := portalauth.From(r.Context())
	var st libraryState
	if !h.withTenant(w, r, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		st, err = loadLibraryState(ctx, tx)
		return err
	}) {
		return
	}
	out := libraryOut{CanManage: p.IsVendor, Items: []libraryItem{}}
	add := func(it libraryItem) {
		it.Enabled = st.enabled[it.ID]
		if !p.IsVendor && (!it.Enabled || adapterlib.HiddenFromCustomers(it.ID)) {
			return
		}
		it.InUse = st.inUse[it.ID]
		it.Connected = st.connected[it.ID]
		if p.IsVendor && it.Enabled {
			at := st.at[it.ID]
			it.EnabledAt, it.EnabledBy = &at, st.by[it.ID]
		}
		if it.DeviceTypes == nil {
			it.DeviceTypes = []string{}
		}
		out.Items = append(out.Items, it)
	}
	for _, a := range adapters.Catalogue() {
		add(libraryItem{ID: a.ID, Name: a.Name, Vendor: a.Vendor, Kind: string(a.Kind),
			Description: a.Description, DeviceTypes: a.DeviceTypes})
	}
	for _, i := range adapterlib.Integrations() {
		add(libraryItem{ID: i.ID, Name: i.Name, Vendor: i.Vendor, Kind: "integration",
			Description: i.Description, DeviceTypes: i.DeviceTypes})
	}
	writeJSON(w, http.StatusOK, out)
}

// SetAdapterEnabled — PUT /api/v1/adapter-library/{adapter_id}
//
// Involve only. Switching off is refused (409) while any of the customer's
// devices uses the adapter, or while the integration is connected.
func (h *Handler) SetAdapterEnabled(w http.ResponseWriter, r *http.Request) {
	p, _ := portalauth.From(r.Context())
	if !p.IsVendor {
		writeErr(w, http.StatusForbidden, "Only Involve can change the adapter library")
		return
	}
	if p.CustomerID == "" {
		writeErr(w, http.StatusBadRequest, "Pick a customer first")
		return
	}
	id := r.PathValue("adapter_id")
	if !adapterlib.IsKnown(id) {
		writeErr(w, http.StatusNotFound, "unknown adapter")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req); err != nil || req.Enabled == nil {
		writeErr(w, http.StatusBadRequest, `body must be {"enabled": true|false}`)
		return
	}
	// The fake adapter is for testing: switching it on needs
	// ALLOW_FAKE_ADAPTER. Switching it off is always allowed.
	if *req.Enabled && id == adapterlib.FakeID && !h.allowFakeAdapter {
		writeErr(w, http.StatusBadRequest, "The fake adapter is for testing and can't be switched on here")
		return
	}
	actor := p.Email
	if actor == "" {
		actor = p.ActorLabel()
	}
	var (
		inUse     int
		connected bool
		changed   bool
	)
	if !h.withTenant(w, r, func(ctx context.Context, tx pgx.Tx) error {
		if *req.Enabled {
			tag, err := tx.Exec(ctx, `
				INSERT INTO customer_adapters (customer_id, adapter_id, enabled_by)
				VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, p.CustomerID, id, actor)
			if err != nil {
				return err
			}
			changed = tag.RowsAffected() > 0
		} else {
			// Lock the row first, then count its users: a device create that
			// checked the row (FOR SHARE) has committed by now and is counted.
			var one int
			err := tx.QueryRow(ctx,
				`SELECT 1 FROM customer_adapters WHERE adapter_id = $1 FOR UPDATE`, id).Scan(&one)
			if errors.Is(err, pgx.ErrNoRows) {
				return nil // already off
			}
			if err != nil {
				return err
			}
			if adapterlib.IsIntegration(id) {
				if err := tx.QueryRow(ctx,
					`SELECT count(*)::int FROM devices WHERE source = $1 AND deleted_at IS NULL`, id).Scan(&inUse); err != nil {
					return err
				}
				cur, err := db.GetIntegration(ctx, tx, id)
				if err != nil {
					return err
				}
				if integrationConnected(cur) {
					connected = true
					return nil
				}
				// Disconnected but still has linked devices: refused too.
				if inUse > 0 {
					return nil
				}
			} else {
				if err := tx.QueryRow(ctx, `
					SELECT count(*)::int FROM devices
					 WHERE source = 'collector' AND protocol = $1 AND deleted_at IS NULL`, id).Scan(&inUse); err != nil {
					return err
				}
				if inUse > 0 {
					return nil
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM customer_adapters WHERE adapter_id = $1`, id); err != nil {
				return err
			}
			changed = true
		}
		if !changed {
			return nil
		}
		return audit.Record(ctx, tx, p.CustomerID, stampActor(p, audit.Entry{
			Action:     "adapter_library.update",
			TargetKind: "adapter",
			TargetID:   id,
			Before:     map[string]any{"adapter_id": id, "enabled": !*req.Enabled},
			After:      map[string]any{"adapter_id": id, "enabled": *req.Enabled},
		}))
	}) {
		return
	}
	if !*req.Enabled && (connected || inUse > 0) {
		msg := devicesUse(inUse) + " this adapter. Move or delete them before switching it off."
		if connected {
			msg = "This integration is connected"
			if inUse > 0 {
				msg += " and " + devicesUse(inUse) + " it"
			}
			msg += ". Disconnect it on the Integrations page before switching it off."
		}
		writeJSON(w, http.StatusConflict, map[string]any{"error": msg, "in_use": inUse, "connected": connected})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "enabled": *req.Enabled, "in_use": inUse})
}

// devicesUse is "1 device uses" / "N devices use".
func devicesUse(n int) string {
	if n == 1 {
		return "1 device uses"
	}
	return strconv.Itoa(n) + " devices use"
}

// adapterEnabled reports whether the caller's customer has the adapter
// enabled, without holding a lock (a pre-check before slow work; the write
// transaction checks again with adapterlib.IsEnabled).
func (h *Handler) adapterEnabled(w http.ResponseWriter, r *http.Request, id string) (enabled, ok bool) {
	ok = h.withTenant(w, r, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		enabled, err = adapterlib.IsEnabled(ctx, tx, id)
		return err
	})
	return enabled, ok
}

// requireAdapterPicker writes a 403 and returns false when the integration
// is off for the caller's customer (its device picker isn't available).
func (h *Handler) requireAdapterPicker(w http.ResponseWriter, r *http.Request, id string) bool {
	enabled, ok := h.adapterEnabled(w, r, id)
	if !ok {
		return false
	}
	if !enabled {
		writeErr(w, http.StatusForbidden, adapterlib.NotEnabledMsg)
		return false
	}
	return true
}

// requireAdapterEnabled writes the 400 and returns false when the adapter is
// off for the caller's customer.
func (h *Handler) requireAdapterEnabled(w http.ResponseWriter, r *http.Request, id string) bool {
	enabled, ok := h.adapterEnabled(w, r, id)
	if !ok {
		return false
	}
	if !enabled {
		writeErr(w, http.StatusBadRequest, adapterlib.NotEnabledMsg)
		return false
	}
	return true
}
