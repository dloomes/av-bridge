package portalapi

import (
	"context"
	"net/http"

	"github.com/dloomes/av-bridge-cloud/internal/adapterlib"
	"github.com/dloomes/av-bridge-cloud/internal/adapters"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/jackc/pgx/v5"
)

// ListAdapters — GET /api/v1/adapters
//
// Returns the static adapter catalogue (see internal/adapters/catalogue.go),
// enriched with a per-adapter count of how many devices in this tenant are
// currently configured to use it. The portal renders this as an /adapters
// page — one card per adapter, "N devices" pill sourced from device_count.
//
// The count join runs under RLS so cross-tenant leakage is impossible even
// if a handler-level bug were to serve the wrong scope. Adapters with zero
// devices still appear (this endpoint is a catalogue, not an inventory).
//
// Adapter library: customer users get only the adapters enabled for their
// customer; Involve users get every adapter, each with its enabled flag.
func (h *Handler) ListAdapters(w http.ResponseWriter, r *http.Request) {
	p, _ := portalauth.From(r.Context())
	cat := adapters.Catalogue()

	counts := map[string]int{}
	var enabled map[string]bool
	ok := h.withTenant(w, r, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		if enabled, err = adapterlib.Enabled(ctx, tx); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT protocol, COUNT(*)::int
			  FROM devices
			 WHERE protocol IS NOT NULL AND protocol <> ''
			   AND deleted_at IS NULL
			 GROUP BY protocol`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var proto string
			var n int
			if err := rows.Scan(&proto, &n); err != nil {
				return err
			}
			counts[proto] = n
		}
		return rows.Err()
	})
	if !ok {
		return
	}

	out := make([]adapters.Info, 0, len(cat))
	for _, a := range cat {
		a.DeviceCount = counts[a.ID]
		a.Enabled = enabled[a.ID]
		if p.IsVendor || (a.Enabled && !adapterlib.HiddenFromCustomers(a.ID)) {
			out = append(out, a)
		}
	}

	writeJSON(w, http.StatusOK, out)
}
