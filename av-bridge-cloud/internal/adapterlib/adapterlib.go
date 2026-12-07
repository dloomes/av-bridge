// Package adapterlib is each customer's adapter library: which device
// protocols (internal/adapters catalogue) and cloud integrations (Poly Lens,
// Neat Pulse) the customer may use. Only Involve switches them on or off.
//
// Storage is an allowlist (customer_adapters, migration 0085): a row means
// enabled. Adapters added in a later release therefore start off for every
// customer, and a new customer starts with an empty library. Migration 0085
// seeded every customer that existed then with every adapter that existed
// then (see TestMigrationSeedMatchesCatalogue).
//
// Every function here runs inside a tenant transaction (RLS limits it to
// the current customer).
package adapterlib

import (
	"context"
	"errors"

	"github.com/dloomes/av-bridge-cloud/internal/adapters"
	"github.com/jackc/pgx/v5"
)

// NotEnabledMsg is the 400 message for a request that uses an adapter the
// customer's library doesn't have.
const NotEnabledMsg = "That adapter isn't enabled for this customer"

// CollectorBlockedMsg is what a Collector reports for a device whose
// protocol isn't in its customer's library. The Collector holds its own
// copy of this text (internal/hub); keep the two the same.
const CollectorBlockedMsg = "Adapter not enabled for this customer — ask Involve to enable it"

// FakeID is the test-only fake adapter. Customers never see it in their
// library or the catalogue; Involve may switch it on only where the cloud
// allows it (ALLOW_FAKE_ADAPTER). Customers with fake devices when the
// library was introduced keep it (migration 0085).
const FakeID = "fake"

// HiddenFromCustomers reports whether customer users must not be shown id.
func HiddenFromCustomers(id string) bool { return id == FakeID }

// Integration is a cloud integration that can be in the library. They are
// run by the cloud's poller, not by Collectors.
type Integration struct {
	ID          string
	Name        string
	Vendor      string
	Description string
	DeviceTypes []string
}

// Integrations are the cloud integrations the library covers, in display
// order. Add new ones here; they start off for every customer.
var integrations = []Integration{
	{ID: "poly_lens", Name: "Poly Lens", Vendor: "HP Poly",
		Description: "Reads Teams Rooms managed in Poly Lens through the Poly Lens cloud API.",
		DeviceTypes: []string{"teams_room"}},
	{ID: "neat_pulse", Name: "Neat Pulse", Vendor: "Neat",
		Description: "Reads Teams Rooms and Zoom Rooms managed in Neat Pulse through the Neat Pulse cloud API.",
		DeviceTypes: []string{"teams_room", "zoom_room"}},
}

// Integrations returns a copy of the integration list.
func Integrations() []Integration {
	out := make([]Integration, len(integrations))
	copy(out, integrations)
	return out
}

// IsIntegration reports whether id is a cloud integration.
func IsIntegration(id string) bool {
	for _, i := range integrations {
		if i.ID == id {
			return true
		}
	}
	return false
}

// IDs returns every adapter id the library can hold: catalogue protocols,
// then integrations.
func IDs() []string {
	out := adapters.SupportedProtocols()
	for _, i := range integrations {
		out = append(out, i.ID)
	}
	return out
}

// IsKnown reports whether id is a protocol or integration.
func IsKnown(id string) bool {
	return adapters.IsSupportedProtocol(id) || IsIntegration(id)
}

// Enabled returns the current customer's enabled adapter ids as a set.
func Enabled(ctx context.Context, tx pgx.Tx) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `SELECT adapter_id FROM customer_adapters`)
	if err != nil {
		return nil, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// EnabledProtocols returns the current customer's enabled device protocols,
// sorted, never nil (an empty library is an empty list, not "no list").
func EnabledProtocols(ctx context.Context, tx pgx.Tx) ([]string, error) {
	set, err := Enabled(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, id := range adapters.SupportedProtocols() {
		if set[id] {
			out = append(out, id)
		}
	}
	return out, nil
}

// IsEnabled reports whether the current customer has id enabled. The row is
// locked FOR SHARE until the transaction ends, so a concurrent switch-off
// (which locks it FOR UPDATE, then counts its users) waits for this
// transaction and sees what it wrote.
func IsEnabled(ctx context.Context, tx pgx.Tx, id string) (bool, error) {
	var one int
	err := tx.QueryRow(ctx,
		`SELECT 1 FROM customer_adapters WHERE adapter_id = $1 FOR SHARE`, id).Scan(&one)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}
