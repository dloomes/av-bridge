package db_test

// Integration test for migration 0085 (adapter library seed). Runs only when
// TEST_DATABASE_URL points at a disposable Postgres.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dloomes/av-bridge-cloud/internal/adapterlib"
	"github.com/dloomes/av-bridge-cloud/internal/db"
)

// Customers that exist when 0085 runs get every adapter that exists then;
// customers created afterwards start with an empty library.
func TestAdapterLibraryMigrationSeed(t *testing.T) {
	base := os.Getenv("TEST_DATABASE_URL")
	if base == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping adapter library migration test")
	}
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	admin, err := pgx.Connect(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(ctx)
	dbName := fmt.Sprintf("adapter_lib_mig_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+dbName); err != nil {
		t.Fatalf("create scratch database: %v", err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(ctx, `DROP DATABASE IF EXISTS `+dbName+` WITH (FORCE)`) })
	u, _ := url.Parse(base)
	u.Path = "/" + dbName
	dsn := u.String()
	if err := db.Migrate(ctx, dsn, quiet); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	su, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer su.Close(ctx)

	library := func(customerID string) []string {
		t.Helper()
		rows, err := su.Query(ctx, `SELECT adapter_id FROM customer_adapters WHERE customer_id = $1 ORDER BY 1`, customerID)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return ids
	}

	// Two customers that "already existed": made, then 0085 run again as it
	// would be on upgrade.
	var existing []string
	for _, name := range []string{"adapter-lib-old-a", "adapter-lib-old-b"} {
		var id string
		if err := su.QueryRow(ctx, `INSERT INTO customers (name) VALUES ($1) RETURNING id::text`, name).Scan(&id); err != nil {
			t.Fatal(err)
		}
		if got := library(id); len(got) != 0 {
			t.Fatalf("customer created after 0085 has %v, want an empty library", got)
		}
		existing = append(existing, id)
	}
	// The first has a live fake device (test adapter), so it keeps fake; a
	// deleted fake device on the second doesn't count.
	for i, deleted := range []bool{false, true} {
		var col string
		if err := su.QueryRow(ctx, `INSERT INTO collectors (customer_id, bridge_collector_id, name, hmac_secret_enc)
			VALUES ($1, $2, 'c', '\x00') RETURNING id::text`, existing[i], fmt.Sprintf("alm-%d", i)).Scan(&col); err != nil {
			t.Fatal(err)
		}
		if _, err := su.Exec(ctx, `INSERT INTO devices (customer_id, collector_id, reported_id, protocol, deleted_at)
			VALUES ($1, $2, 'f', 'fake', CASE WHEN $3::bool THEN now() END)`, existing[i], col, deleted); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := su.Exec(ctx, `DELETE FROM schema_migrations WHERE version = 85`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, dsn, quiet); err != nil {
		t.Fatalf("re-run 0085: %v", err)
	}
	var want []string
	for _, id := range adapterlib.IDs() {
		if id != adapterlib.FakeID {
			want = append(want, id)
		}
	}
	withFake := append(slices.Clone(want), adapterlib.FakeID)
	slices.Sort(want)
	slices.Sort(withFake)
	if got := library(existing[0]); !slices.Equal(got, withFake) {
		t.Errorf("customer with a fake device: library = %v\nwant %v", got, withFake)
	}
	if got := library(existing[1]); !slices.Equal(got, want) {
		t.Errorf("customer without live fake devices: library = %v\nwant every adapter but fake %v", got, want)
	}
	// FORCE row level security is back on customers and devices.
	for _, table := range []string{"customers", "devices"} {
		var forced bool
		if err := su.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = $1`, table).Scan(&forced); err != nil {
			t.Fatal(err)
		}
		if !forced {
			t.Errorf("0085 left FORCE ROW LEVEL SECURITY off on %s", table)
		}
	}

	// A customer onboarded afterwards (vendor onboarding path) is empty.
	st, err := db.New(ctx, dsnAs(dsn, "app_admin", "app_admin_dev"), dsnAs(dsn, "app_tenant", "app_tenant_dev"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	res, err := st.CreateCustomer(ctx, db.CreateCustomerOptions{Name: "adapter-lib-new"})
	if err != nil {
		t.Fatal(err)
	}
	if got := library(res.CustomerID); len(got) != 0 {
		t.Errorf("onboarded customer library = %v, want empty", got)
	}
}

func dsnAs(dsn, user, pass string) string {
	u, _ := url.Parse(dsn)
	u.User = url.UserPassword(user, pass)
	return u.String()
}
