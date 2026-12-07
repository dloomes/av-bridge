package bridgecfg_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/dloomes/av-bridge-cloud/internal/bridgecfg"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/secrets"
)

// Adapter library: a Collector's first-run seed only creates devices whose
// protocol is enabled for the customer; the rest are skipped.
func TestSeedSkipsDisabledProtocols(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set — skipping seed library test")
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
	cipher, err := secrets.NewAESGCMFromHexKey(strings.Repeat("cd", 32))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "seed-library-secret"
	enc, _ := cipher.Encrypt([]byte(secret))
	var cust, bridgeID string
	if err := su.QueryRow(ctx, `INSERT INTO customers (name) VALUES ('seed-library') RETURNING id::text`).Scan(&cust); err != nil {
		t.Fatal(err)
	}
	if _, err := su.Exec(ctx, `INSERT INTO customer_adapters (customer_id, adapter_id) VALUES ($1, 'ping')`, cust); err != nil {
		t.Fatal(err)
	}
	if err := su.QueryRow(ctx, `INSERT INTO collectors (customer_id, bridge_collector_id, name, hmac_secret_enc)
	                            VALUES ($1::uuid, 'seedlib-' || $1::uuid::text, 'seedlib', $2)
	                            RETURNING bridge_collector_id`, cust, enc).Scan(&bridgeID); err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"collector_id": bridgeID, "devices": []map[string]any{
		{"id": "p1", "protocol": "ping", "address": "192.0.2.1"},
		{"id": "s1", "protocol": "sony_bravia", "address": "192.0.2.2"},
	}})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req := httptest.NewRequest("PUT", "/bridge/config", bytes.NewReader(body))
	req.Header.Set("X-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	rec := httptest.NewRecorder()
	bridgecfg.NewHandler(st, cipher, quiet).Put(rec, req)
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"inserted":1`) || !strings.Contains(rec.Body.String(), `"skipped":1`) {
		t.Fatalf("seed: %d %s", rec.Code, rec.Body.String())
	}
	var ids string
	if err := su.QueryRow(ctx, `SELECT string_agg(reported_id, ',' ORDER BY reported_id) FROM devices WHERE customer_id = $1`, cust).Scan(&ids); err != nil {
		t.Fatal(err)
	}
	if ids != "p1" {
		t.Errorf("seeded devices = %q, want only p1", ids)
	}
}
