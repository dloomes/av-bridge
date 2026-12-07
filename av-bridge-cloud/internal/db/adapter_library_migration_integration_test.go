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
	if _, err := su.Exec(ctx, `DELETE FROM schema_migrations WHERE version = 85`); err != nil {
		t.Fatal(err)
	}
	if err := db.Migrate(ctx, dsn, quiet); err != nil {
		t.Fatalf("re-run 0085: %v", err)
	}
	want := adapterlib.IDs()
	slices.Sort(want)
	for _, id := range existing {
		if got := library(id); !slices.Equal(got, want) {
			t.Errorf("existing customer %s library = %v\nwant every current adapter %v", id, got, want)
		}
	}
	// FORCE row level security is back on customers after the seed.
	var forced bool
	if err := su.QueryRow(ctx, `SELECT relforcerowsecurity FROM pg_class WHERE relname = 'customers'`).Scan(&forced); err != nil {
		t.Fatal(err)
	}
	if !forced {
		t.Error("0085 left FORCE ROW LEVEL SECURITY off on customers")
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
