package portalapi

// Integration tests for the adapter library: Involve-only switches, the
// in-use refusal, audit, and enforcement on the catalogue, device create
// and update, integrations and the customer's own reads. Runs only when
// TEST_DATABASE_URL points at a disposable Postgres.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/dloomes/av-bridge-cloud/internal/adapterlib"
	"github.com/dloomes/av-bridge-cloud/internal/adapters"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/dloomes/av-bridge-cloud/internal/secrets"
)

// enableAdapters puts ids (every adapter when none are given) in the
// customer's library, as Involve would. Test customers start empty.
func enableAdapters(t *testing.T, su *pgx.Conn, customerID string, ids ...string) {
	t.Helper()
	if len(ids) == 0 {
		ids = adapterlib.IDs()
	}
	if _, err := su.Exec(context.Background(), `
		INSERT INTO customer_adapters (customer_id, adapter_id)
		SELECT $1::uuid, unnest($2::text[]) ON CONFLICT DO NOTHING`, customerID, ids); err != nil {
		t.Fatalf("enable adapters: %v", err)
	}
}

func TestAdapterLibrary(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping adapter library test")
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

	// A customer made through the normal onboarding path starts empty.
	created, err := st.CreateCustomer(ctx, db.CreateCustomerOptions{Name: "adapter-lib-fake"})
	if err != nil {
		t.Fatalf("create customer: %v", err)
	}
	cust := created.CustomerID
	if n := q(`SELECT count(*)::text FROM customer_adapters WHERE customer_id = $1`, cust); n != "0" {
		t.Fatalf("new customer has %s adapters, want an empty library", n)
	}
	col := q(`INSERT INTO collectors (customer_id, bridge_collector_id, name, hmac_secret_enc, last_seen_at)
	          VALUES ($1::uuid, 'al-' || $1::text, 'al', '\x00', now()) RETURNING id::text`, cust)

	cipher, err := secrets.NewAESGCMFromHexKey(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	var degraded atomic.Bool
	lens := newFakeLens(t, &degraded)
	h := New(st, cipher, nil, nil, nil, quiet).SetLensBaseURLs(lens.URL+"/token", lens.URL+"/graphql")

	all := map[string]struct{}{}
	for p := range portalauth.KnownPermissions {
		all[p] = struct{}{}
	}
	principals := map[string]portalauth.Principal{
		"admin":  {UserID: "00000000-0000-0000-0000-0000000000b1", Email: "cust.admin@example.test", CustomerID: cust, Permissions: all, Role: "admin"},
		"vendor": {UserID: "00000000-0000-0000-0000-0000000000b2", Email: "vendor.user@example.test", CustomerID: cust, IsVendor: true, Role: "operator"},
		// An Involve user who hasn't picked a customer.
		"vendor-unscoped": {UserID: "00000000-0000-0000-0000-0000000000b3", Email: "vendor.user@example.test", IsVendor: true, Role: "admin"},
	}
	mux := http.NewServeMux()
	gate := func(perm string, f http.HandlerFunc) http.Handler { return portalauth.RequirePermission(perm)(f) }
	mux.Handle("GET /api/v1/adapters", gate(portalauth.PermViewDashboard, h.ListAdapters))
	mux.Handle("GET /api/v1/adapter-library", gate(portalauth.PermViewDashboard, h.GetAdapterLibrary))
	mux.Handle("PUT /api/v1/adapter-library/{adapter_id}", http.HandlerFunc(h.SetAdapterEnabled))
	mux.Handle("POST /api/v1/devices", gate(portalauth.PermDeviceCRUD, h.CreateDevice))
	mux.Handle("PATCH /api/v1/devices/{id}", gate(portalauth.PermDeviceCRUD, h.UpdateDevice))
	mux.Handle("DELETE /api/v1/devices/{id}", gate(portalauth.PermDeviceCRUD, h.DeleteDevice))
	mux.Handle("GET /api/v1/integrations", gate(portalauth.PermViewDashboard, h.ListIntegrations))
	mux.Handle("PUT /api/v1/integrations/poly_lens", gate(portalauth.PermIntegrationManage, h.PutPolyLens))
	mux.Handle("DELETE /api/v1/integrations/poly_lens", gate(portalauth.PermIntegrationManage, h.DeletePolyLens))
	mux.Handle("PUT /api/v1/integrations/neat_pulse", gate(portalauth.PermIntegrationManage, h.PutNeatPulse))
	mux.Handle("GET /api/v1/integrations/neat_pulse/devices", gate(portalauth.PermDeviceCRUD, h.ListNeatPulseDevices))
	mux.Handle("GET /api/v1/integrations/poly_lens/devices", gate(portalauth.PermDeviceCRUD, h.ListPolyLensDevices))
	call := func(who, method, path string, body any) (int, string) {
		t.Helper()
		var rdr io.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			rdr = bytes.NewReader(b)
		}
		req := httptest.NewRequest(method, path, rdr)
		req = req.WithContext(portalauth.ContextWithPrincipal(req.Context(), principals[who]))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	toggle := func(who, id string, on bool) (int, string) {
		t.Helper()
		return call(who, "PUT", "/api/v1/adapter-library/"+id, map[string]any{"enabled": on})
	}
	library := func(who string) libraryOut {
		t.Helper()
		code, body := call(who, "GET", "/api/v1/adapter-library", nil)
		if code != 200 {
			t.Fatalf("library as %s: %d %s", who, code, body)
		}
		var out libraryOut
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	catalogue := func(who string) []adapters.Info {
		t.Helper()
		code, body := call(who, "GET", "/api/v1/adapters", nil)
		if code != 200 {
			t.Fatalf("adapters as %s: %d %s", who, code, body)
		}
		var out []adapters.Info
		if err := json.Unmarshal([]byte(body), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	// Empty library: the customer sees nothing, Involve sees everything off.
	if lib := library("admin"); lib.CanManage || len(lib.Items) != 0 {
		t.Errorf("customer view of empty library: %+v", lib)
	}
	vlib := library("vendor")
	if !vlib.CanManage || len(vlib.Items) != len(adapterlib.IDs()) {
		t.Fatalf("vendor view: can_manage=%v items=%d want %d", vlib.CanManage, len(vlib.Items), len(adapterlib.IDs()))
	}
	for _, it := range vlib.Items {
		if it.Enabled {
			t.Errorf("%s enabled in an empty library", it.ID)
		}
	}
	if n := len(catalogue("admin")); n != 0 {
		t.Errorf("customer catalogue of empty library has %d adapters", n)
	}

	// Only Involve can switch adapters.
	if code, _ := toggle("admin", "ping", true); code != 403 {
		t.Errorf("customer switch on = %d, want 403", code)
	}
	if code, _ := toggle("vendor", "no_such_adapter", true); code != 404 {
		t.Errorf("unknown adapter = %d, want 404", code)
	}
	if code, _ := call("vendor", "PUT", "/api/v1/adapter-library/ping", map[string]any{}); code != 400 {
		t.Errorf("missing enabled = %d, want 400", code)
	}
	for _, id := range []string{"ping", "rest", "poly_lens"} {
		if code, body := toggle("vendor", id, true); code != 200 {
			t.Fatalf("vendor enable %s: %d %s", id, code, body)
		}
	}
	if code, _ := toggle("vendor", "ping", true); code != 200 {
		t.Errorf("enabling twice = %d, want 200 (no-op)", code)
	}
	lib := library("admin")
	got := map[string]bool{}
	for _, it := range lib.Items {
		got[it.ID] = it.Enabled
		if it.EnabledBy != "" || it.EnabledAt != nil {
			t.Errorf("customer view shows who enabled %s", it.ID)
		}
	}
	if len(got) != 3 || !got["ping"] || !got["rest"] || !got["poly_lens"] {
		t.Errorf("customer library after enabling = %v", got)
	}
	for _, it := range library("vendor").Items {
		if it.ID == "ping" && (it.EnabledBy != "vendor.user@example.test" || it.EnabledAt == nil) {
			t.Errorf("vendor view of ping: by %q at %v", it.EnabledBy, it.EnabledAt)
		}
	}

	// The catalogue endpoint: customers get enabled only; Involve gets all
	// with the flag.
	cat := catalogue("admin")
	if len(cat) != 2 {
		t.Errorf("customer catalogue = %d adapters, want 2 (ping, rest)", len(cat))
	}
	for _, a := range cat {
		if !a.Enabled || (a.ID != "ping" && a.ID != "rest") {
			t.Errorf("customer catalogue entry %s enabled=%v", a.ID, a.Enabled)
		}
	}
	vcat := catalogue("vendor")
	if len(vcat) != len(adapters.Catalogue()) {
		t.Errorf("vendor catalogue = %d, want %d", len(vcat), len(adapters.Catalogue()))
	}
	for _, a := range vcat {
		if a.Enabled != (a.ID == "ping" || a.ID == "rest") {
			t.Errorf("vendor catalogue %s enabled=%v", a.ID, a.Enabled)
		}
	}

	// Device create: a disabled protocol is refused, an enabled one works.
	code, body := call("admin", "POST", "/api/v1/devices", map[string]any{
		"collector_id": col, "reported_id": "al-sony", "name": "Sony", "type": "display", "protocol": "sony_bravia", "address": "192.0.2.10"})
	if code != 400 || !strings.Contains(body, adapterlib.NotEnabledMsg) {
		t.Errorf("create with disabled protocol: %d %s", code, body)
	}
	code, body = call("admin", "POST", "/api/v1/devices", map[string]any{
		"collector_id": col, "reported_id": "al-ping", "name": "Ping", "type": "display", "protocol": "ping", "address": "192.0.2.11"})
	if code != 201 && code != 200 {
		t.Fatalf("create with enabled protocol: %d %s", code, body)
	}
	var made struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &made)

	// Device update: changing to a disabled protocol is refused; other edits
	// and changes to enabled protocols work.
	if code, body := call("admin", "PATCH", "/api/v1/devices/"+made.ID, map[string]any{"protocol": "sony_bravia"}); code != 400 || !strings.Contains(body, adapterlib.NotEnabledMsg) {
		t.Errorf("retype to disabled protocol: %d %s", code, body)
	}
	if code, body := call("admin", "PATCH", "/api/v1/devices/"+made.ID, map[string]any{"name": "Ping renamed", "protocol": "ping"}); code != 200 {
		t.Errorf("edit keeping protocol: %d %s", code, body)
	}

	// Switching off while in use is refused with the count.
	code, body = toggle("vendor", "ping", false)
	if code != 409 || !strings.Contains(body, "1 device uses") || !strings.Contains(body, `"in_use":1`) {
		t.Errorf("disable in use: %d %s", code, body)
	}
	for _, it := range library("vendor").Items {
		if it.ID == "ping" && (!it.Enabled || it.InUse != 1) {
			t.Errorf("ping after refused disable: enabled=%v in_use=%d", it.Enabled, it.InUse)
		}
	}
	// Moving the device to another enabled protocol frees ping.
	if code, body := call("admin", "PATCH", "/api/v1/devices/"+made.ID, map[string]any{"protocol": "rest"}); code != 200 {
		t.Fatalf("retype to enabled protocol: %d %s", code, body)
	}
	if code, body := toggle("vendor", "ping", false); code != 200 {
		t.Errorf("disable unused: %d %s", code, body)
	}
	if code, _ := toggle("vendor", "ping", false); code != 200 {
		t.Errorf("disabling twice = %d, want 200 (no-op)", code)
	}
	// A deleted device doesn't hold its protocol on.
	if code, body := call("admin", "DELETE", "/api/v1/devices/"+made.ID, nil); code != 204 && code != 200 {
		t.Fatalf("delete device: %d %s", code, body)
	}
	if code, body := toggle("vendor", "rest", false); code != 200 {
		t.Errorf("disable after device deleted: %d %s", code, body)
	}

	// Audit: one row per real change (no-ops aren't audited), with the actor,
	// adapter and direction.
	rows, err := su.Query(ctx, `
		SELECT actor, target_id, ("after"->>'enabled')::bool, actor_is_vendor
		  FROM audit_log WHERE customer_id = $1 AND action = 'adapter_library.update' ORDER BY id`, cust)
	if err != nil {
		t.Fatal(err)
	}
	type auditRow struct {
		actor, id string
		on, vendor bool
	}
	var audits []auditRow
	for rows.Next() {
		var a auditRow
		if err := rows.Scan(&a.actor, &a.id, &a.on, &a.vendor); err != nil {
			t.Fatal(err)
		}
		audits = append(audits, a)
	}
	rows.Close()
	want := []auditRow{
		{"vendor.user@example.test", "ping", true, true},
		{"vendor.user@example.test", "rest", true, true},
		{"vendor.user@example.test", "poly_lens", true, true},
		{"vendor.user@example.test", "ping", false, true},
		{"vendor.user@example.test", "rest", false, true},
	}
	if len(audits) != len(want) {
		t.Fatalf("audit rows = %+v, want %+v", audits, want)
	}
	for i := range want {
		if audits[i] != want[i] {
			t.Errorf("audit %d = %+v, want %+v", i, audits[i], want[i])
		}
	}

	// Integrations: Neat Pulse is off, so its card is hidden from the
	// customer and connecting it is refused.
	_, body = call("admin", "GET", "/api/v1/integrations", nil)
	if strings.Contains(body, `"neat_pulse"`) || !strings.Contains(body, `"poly_lens"`) {
		t.Errorf("customer integrations list should hide neat_pulse only: %s", body)
	}
	_, body = call("vendor", "GET", "/api/v1/integrations", nil)
	if !strings.Contains(body, `"provider":"neat_pulse","status":"not_connected"`) || !strings.Contains(body, `"enabled":false`) {
		t.Errorf("vendor integrations list should show neat_pulse switched off: %s", body)
	}
	if code, body := call("admin", "PUT", "/api/v1/integrations/neat_pulse", map[string]any{"org_id": "org", "api_key": "k"}); code != 400 || !strings.Contains(body, adapterlib.NotEnabledMsg) {
		t.Errorf("connect disabled integration: %d %s", code, body)
	}
	if code, body := call("admin", "GET", "/api/v1/integrations/neat_pulse/devices", nil); code != 403 {
		t.Errorf("device picker of a disabled integration: %d %s", code, body)
	}
	// Poly Lens is on: it connects, and can't then be switched off.
	if code, body := call("admin", "PUT", "/api/v1/integrations/poly_lens", map[string]any{"client_id": "c", "client_secret": fakeLensSecret, "account_id": "acct-a"}); code != 200 {
		t.Fatalf("connect enabled integration: %d %s", code, body)
	}
	if code, body := toggle("vendor", "poly_lens", false); code != 409 || !strings.Contains(body, "connected") {
		t.Errorf("disable connected integration: %d %s", code, body)
	}
	// A Lens device, then disconnect: the linked device still holds it on.
	code, body = call("admin", "POST", "/api/v1/devices", map[string]any{
		"source": "poly_lens", "type": "teams_room", "platform": "windows", "external_id": "ext-free", "name": "Lens room"})
	if code != 201 && code != 200 {
		t.Fatalf("create Lens device: %d %s", code, body)
	}
	var lensDev struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(body), &lensDev)
	if code, body := call("admin", "DELETE", "/api/v1/integrations/poly_lens", nil); code != 204 {
		t.Fatalf("disconnect: %d %s", code, body)
	}
	if code, body := toggle("vendor", "poly_lens", false); code != 409 || !strings.Contains(body, `"in_use":1`) {
		t.Errorf("disable disconnected integration with a linked device: %d %s", code, body)
	}
	for _, it := range library("vendor").Items {
		if it.ID == "poly_lens" && !it.Enabled {
			t.Error("poly_lens switched off despite the refusal")
		}
	}
	if code, body := call("admin", "DELETE", "/api/v1/devices/"+lensDev.ID, nil); code != 204 && code != 200 {
		t.Fatalf("delete Lens device: %d %s", code, body)
	}
	if code, body := toggle("vendor", "poly_lens", false); code != 200 {
		t.Errorf("disable disconnected integration: %d %s", code, body)
	}
	if code, body := call("admin", "GET", "/api/v1/integrations/poly_lens/devices", nil); code != 403 {
		t.Errorf("device picker after switch-off: %d %s", code, body)
	}
	if code, body := call("admin", "PUT", "/api/v1/integrations/poly_lens", map[string]any{"client_id": "c", "client_secret": fakeLensSecret, "account_id": "acct-a"}); code != 400 || !strings.Contains(body, adapterlib.NotEnabledMsg) {
		t.Errorf("reconnect after switch-off: %d %s", code, body)
	}

	// No customer picked: refused both ways.
	for _, on := range []bool{true, false} {
		if code, body := toggle("vendor-unscoped", "ping", on); code != 400 || !strings.Contains(body, "Pick a customer first") {
			t.Errorf("unscoped vendor enabled=%v: %d %s", on, code, body)
		}
	}

	// The fake adapter: hidden from customers, and Involve can only switch
	// it on where ALLOW_FAKE_ADAPTER is set. Switching off always works.
	if code, body := toggle("vendor", "fake", true); code != 400 {
		t.Errorf("enable fake without the flag: %d %s", code, body)
	}
	h.SetAllowFakeAdapter(true)
	if code, body := toggle("vendor", "fake", true); code != 200 {
		t.Errorf("enable fake with the flag: %d %s", code, body)
	}
	for _, it := range library("admin").Items {
		if it.ID == "fake" {
			t.Error("customer library shows the fake adapter")
		}
	}
	for _, a := range catalogue("admin") {
		if a.ID == "fake" {
			t.Error("customer catalogue shows the fake adapter")
		}
	}
	var vendorSeesFake bool
	for _, a := range catalogue("vendor") {
		vendorSeesFake = vendorSeesFake || (a.ID == "fake" && a.Enabled)
	}
	if !vendorSeesFake {
		t.Error("Involve should see fake, enabled")
	}
	h.SetAllowFakeAdapter(false)
	if code, body := toggle("vendor", "fake", false); code != 200 {
		t.Errorf("disable fake without the flag: %d %s", code, body)
	}
}
