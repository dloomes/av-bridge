package portalapi

// Integration test: deleting a collector clears its devices' history in
// batches, reports "press Delete again" when it runs out of time, and
// leaves other collectors' data alone. Runs only with TEST_DATABASE_URL.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
)

func TestDeleteCollectorClearsHistoryInBatches(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping delete collector test")
	}
	ctx := context.Background()
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := db.Migrate(ctx, dsn, quiet); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	su, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer su.Close(ctx)
	as := func(user, pass string) string {
		u, _ := url.Parse(dsn)
		u.User = url.UserPassword(user, pass)
		return u.String()
	}
	st, err := db.New(ctx, as("app_admin", "app_admin_dev"), as("app_tenant", "app_tenant_dev"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := su.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}

	cust := q(`INSERT INTO customers (name) VALUES ('delete-collector-fake') RETURNING id::text`)
	newCollector := func(name string) string {
		return q(`INSERT INTO collectors (customer_id, bridge_collector_id, name, hmac_secret_enc, last_seen_at)
		          VALUES ($1::uuid, $2 || '-' || $1::text, $2, '\x00', now()) RETURNING id::text`, cust, name)
	}
	gone, kept := newCollector("dc-gone"), newCollector("dc-kept")
	// The collector being deleted has only a soft-deleted device (live
	// devices are refused); the other keeps a live one.
	goneDev := q(`INSERT INTO devices (customer_id, collector_id, reported_id, name, type, protocol, address, deleted_at)
	              VALUES ($1, $2, 'gd', 'gone device', 'display', 'ping', '10.0.0.1', now()) RETURNING id::text`, cust, gone)
	keptDev := q(`INSERT INTO devices (customer_id, collector_id, reported_id, name, type, protocol, address)
	              VALUES ($1, $2, 'kd', 'kept device', 'display', 'ping', '10.0.0.2') RETURNING id::text`, cust, kept)
	for _, d := range []string{goneDev, keptDev} {
		q(`WITH i AS (INSERT INTO telemetry (customer_id, device_id, status, ts)
		              SELECT $1, $2, 'online', now() - g * interval '1 minute' FROM generate_series(1, 25) g
		              RETURNING 1) SELECT count(*)::text FROM i`, cust, d)
		q(`WITH i AS (INSERT INTO events (customer_id, device_id, event_type, ts)
		              SELECT $1, $2, 'status', now() FROM generate_series(1, 12) g
		              RETURNING 1) SELECT count(*)::text FROM i`, cust, d)
	}
	for _, c := range []string{gone, kept} {
		q(`WITH i AS (INSERT INTO collector_logs (customer_id, collector_id, ts, level, msg)
		              SELECT $1, $2, now(), 'INFO', 'x' FROM generate_series(1, 13) g
		              RETURNING 1) SELECT count(*)::text FROM i`, cust, c)
	}

	all := map[string]struct{}{}
	for p := range portalauth.KnownPermissions {
		all[p] = struct{}{}
	}
	pr := portalauth.Principal{UserID: "00000000-0000-0000-0000-0000000000e3", CustomerID: cust, Permissions: all}
	h := New(st, nil, nil, nil, nil, quiet)
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /collectors/{id}", h.DeleteCollector)
	del := func(id string) (int, string) {
		t.Helper()
		req := httptest.NewRequest("DELETE", "/collectors/"+id, nil)
		req = req.WithContext(portalauth.ContextWithPrincipal(req.Context(), pr))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	oldBudget, oldBatch := deleteCollectorBudget, deleteCollectorBatch
	t.Cleanup(func() { deleteCollectorBudget, deleteCollectorBatch = oldBudget, oldBatch })
	deleteCollectorBatch = 10

	// Out of time: told to press Delete again, collector still there.
	deleteCollectorBudget = time.Nanosecond
	code, body := del(gone)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "Press Delete again") {
		t.Fatalf("out of time = %d %s, want 503 press Delete again", code, body)
	}
	if n := q(`SELECT count(*)::text FROM collectors WHERE id = $1`, gone); n != "1" {
		t.Fatalf("collector deleted despite running out of time")
	}

	// With time: deleted, history gone in several batches, the other
	// collector's data untouched.
	deleteCollectorBudget = 20 * time.Second
	code, body = del(gone)
	if code != http.StatusNoContent {
		t.Fatalf("delete = %d %s, want 204", code, body)
	}
	checks := []struct{ sql, arg, want string }{
		{`SELECT count(*)::text FROM collectors WHERE id = $1`, gone, "0"},
		{`SELECT count(*)::text FROM devices WHERE id = $1`, goneDev, "0"},
		{`SELECT count(*)::text FROM telemetry WHERE device_id = $1`, goneDev, "0"},
		{`SELECT count(*)::text FROM events WHERE device_id = $1`, goneDev, "0"},
		{`SELECT count(*)::text FROM collector_logs WHERE collector_id = $1`, gone, "0"},
		{`SELECT count(*)::text FROM telemetry WHERE device_id = $1`, keptDev, "25"},
		{`SELECT count(*)::text FROM events WHERE device_id = $1`, keptDev, "12"},
		{`SELECT count(*)::text FROM collector_logs WHERE collector_id = $1`, kept, "13"},
	}
	for _, c := range checks {
		if got := q(c.sql, c.arg); got != c.want {
			t.Errorf("%s [%s] = %s, want %s", c.sql, c.arg, got, c.want)
		}
	}

	// A collector with a live device is still refused.
	code, body = del(kept)
	if code != http.StatusConflict {
		t.Errorf("delete with live device = %d %s, want 409", code, body)
	}
}
