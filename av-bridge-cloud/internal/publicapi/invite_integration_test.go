package publicapi

// Integration test for invite emails: POST /users with send_invite, the
// resend endpoint, and redeeming the emailed link through CompleteReset.
// Runs only when TEST_DATABASE_URL points at a disposable Postgres 16.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/notify"
	"github.com/dloomes/av-bridge-cloud/internal/portalapi"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

func TestInviteEmails(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set - skipping invite test")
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
	t.Cleanup(func() { su.Close(ctx) })
	as := func(user, pass string) string {
		u, _ := url.Parse(dsn)
		u.User = url.UserPassword(user, pass)
		return u.String()
	}
	st, err := db.New(ctx, as("app_admin", "app_admin_dev"), as("app_tenant", "app_tenant_dev"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)

	q := func(sql string, args ...any) string {
		t.Helper()
		var s string
		if err := su.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		return s
	}
	slug := "inv" + rmHex(t, 4)
	cust := q(`INSERT INTO customers (name, slug, display_name) VALUES ($1, $1, 'Acme Rooms') RETURNING id::text`, slug)
	adminRole := q(`INSERT INTO roles (customer_id, name) VALUES ($1, 'admin') RETURNING id::text`, cust)
	all := map[string]struct{}{}
	for p := range portalauth.KnownPermissions {
		all[p] = struct{}{}
		if _, err := su.Exec(ctx, `INSERT INTO role_permissions (role_id, permission) VALUES ($1, $2)`, adminRole, p); err != nil {
			t.Fatal(err)
		}
	}
	adminID := q(`INSERT INTO users (customer_id, email, password_hash) VALUES ($1, $2, 'x') RETURNING id::text`, cust, slug+".admin@example.test")
	if _, err := su.Exec(ctx, `INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)`, adminID, adminRole); err != nil {
		t.Fatal(err)
	}
	admin := portalauth.Principal{UserID: adminID, CustomerID: cust, Permissions: all}

	type sent struct{ to, subject, html, text string }
	var outbox []sent
	var sendErr error
	pub := NewHandler(st, quiet, notify.SMTPConfig{}, "https://app.example.test", false, nil, "")
	pub.inviteSend = func(_ context.Context, _ *Handler, to, subject, htmlBody, textBody string) error {
		if sendErr != nil {
			return sendErr
		}
		outbox = append(outbox, sent{to, subject, htmlBody, textBody})
		return nil
	}
	portal := portalapi.New(st, nil, nil, nil, nil, quiet).SetInviter(pub)

	mux := http.NewServeMux()
	mux.HandleFunc("POST /users", portal.CreateUser)
	mux.HandleFunc("POST /users/{id}/invite", portal.InviteUser)
	mux.HandleFunc("POST /complete", pub.CompleteReset)
	call := func(method, path string, body any) (int, map[string]any) {
		t.Helper()
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, path, bytes.NewReader(b))
		req = req.WithContext(portalauth.ContextWithPrincipal(req.Context(), admin))
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		out := map[string]any{}
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	tokenRE := regexp.MustCompile(`/reset-password\?token=([0-9a-f]{64})&invite=1`)
	linkToken := func(m sent) string {
		t.Helper()
		got := tokenRE.FindStringSubmatch(m.text)
		if got == nil {
			t.Fatalf("no set-password link in email: %s", m.text)
		}
		return got[1]
	}

	// 1. Neither a password nor an invite: refused.
	newEmail := slug + ".new@example.test"
	if code, body := call("POST", "/users", map[string]any{"email": newEmail, "role_ids": []string{adminRole}}); code != http.StatusBadRequest {
		t.Fatalf("create with no password or invite: %d %v, want 400", code, body)
	}

	// 2. Invite with no password: created, emailed a branded 7-day link.
	code, body := call("POST", "/users", map[string]any{
		"email": newEmail, "full_name": "New Person", "role_ids": []string{adminRole}, "send_invite": true,
	})
	if code != 200 || body["invite_sent"] != true {
		t.Fatalf("create with invite: %d %v", code, body)
	}
	newID, _ := body["id"].(string)
	if len(outbox) != 1 || outbox[0].to != newEmail {
		t.Fatalf("want one email to the new user, got %+v", outbox)
	}
	first := outbox[0]
	if !strings.Contains(first.subject, "Acme Rooms") || !strings.Contains(first.text, "New Person") ||
		!strings.Contains(first.text, "https://"+slug+".example.test/reset-password?token=") ||
		!strings.Contains(first.text, "7 days") {
		t.Errorf("invite email content: %q\n%s", first.subject, first.text)
	}
	firstToken := linkToken(first)
	var ttl time.Duration
	if err := su.QueryRow(ctx, `SELECT max(expires_at) - now() FROM password_reset_tokens WHERE user_id = $1`, newID).Scan(&ttl); err != nil {
		t.Fatal(err)
	}
	if ttl < 6*24*time.Hour || ttl > 7*24*time.Hour {
		t.Errorf("invite link lifetime %v, want about 7 days", ttl)
	}
	if n := q(`SELECT count(*)::text FROM audit_log WHERE action = 'user.invite' AND target_id = $1`, newID); n != "1" {
		t.Errorf("user.invite audit entries: %s, want 1", n)
	}

	// 3. Resend: a new link, and the first one stops working.
	if code, body := call("POST", "/users/"+newID+"/invite", nil); code != http.StatusNoContent {
		t.Fatalf("resend: %d %v", code, body)
	}
	if len(outbox) != 2 {
		t.Fatalf("resend sent %d emails in all, want 2", len(outbox))
	}
	secondToken := linkToken(outbox[1])
	if code, _ := call("POST", "/complete", map[string]any{"token": firstToken, "new_password": "the-first-link-password"}); code != http.StatusBadRequest {
		t.Errorf("first link after a resend: %d, want 400", code)
	}

	// 4. The new link sets the password.
	if code, body := call("POST", "/complete", map[string]any{"token": secondToken, "new_password": "my-own-chosen-password"}); code != http.StatusNoContent {
		t.Fatalf("complete with invite link: %d %v", code, body)
	}
	hash := q(`SELECT password_hash FROM users WHERE id = $1`, newID)
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte("my-own-chosen-password")) != nil {
		t.Error("invited user's password wasn't set by the link")
	}

	// 5. Invite alongside a password the admin chose: both work.
	code, body = call("POST", "/users", map[string]any{
		"email": slug + ".both@example.test", "password": "an-admin-chosen-password", "role_ids": []string{adminRole}, "send_invite": true,
	})
	if code != 200 || body["invite_sent"] != true || len(outbox) != 3 {
		t.Fatalf("create with password and invite: %d %v (%d emails)", code, body, len(outbox))
	}

	// 6. A failed send still creates the user and says so.
	sendErr = errors.New("smtp down")
	code, body = call("POST", "/users", map[string]any{
		"email": slug + ".fail@example.test", "role_ids": []string{adminRole}, "send_invite": true,
	})
	if code != 200 || body["invite_sent"] != false || body["invite_error"] == nil || body["id"] == nil {
		t.Fatalf("create when email fails: %d %v", code, body)
	}
	sendErr = nil

	// 7. Disabled and Entra-only users can't be invited; unknown ids are 404.
	disabled := q(`INSERT INTO users (customer_id, email, password_hash, disabled_at) VALUES ($1, $2, 'x', now()) RETURNING id::text`, cust, slug+".off@example.test")
	entraOnly := q(`INSERT INTO users (customer_id, email, entra_sub) VALUES ($1, $2, $3) RETURNING id::text`, cust, slug+".entra@example.test", "sub-"+slug)
	for _, id := range []string{disabled, entraOnly} {
		if code, body := call("POST", "/users/"+id+"/invite", nil); code != http.StatusConflict {
			t.Errorf("invite ineligible user: %d %v, want 409", code, body)
		}
	}
	if code, _ := call("POST", "/users/00000000-0000-0000-0000-000000000000/invite", nil); code != http.StatusNotFound {
		t.Errorf("invite unknown user: %d, want 404", code)
	}
	if len(outbox) != 3 {
		t.Errorf("ineligible invites sent email: %d in all, want 3", len(outbox))
	}
}
