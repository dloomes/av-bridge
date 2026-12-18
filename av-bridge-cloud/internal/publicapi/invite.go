package publicapi

import (
	"context"
	"errors"
	"fmt"
	"html"
	"strings"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/notify"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/jackc/pgx/v5"
)

// Invite emails — sent when an admin adds a user (or presses "Email a
// set-password link" later). They reuse the password reset machinery: the
// token lives in password_reset_tokens and the link lands on the same
// /reset-password page, so redeeming one goes through CompleteReset.
// Only the lifetime and the wording differ.

// inviteTokenTTL is longer than a reset link's hour: an invite may sit in
// an inbox over a weekend before the new user gets to it.
const inviteTokenTTL = 7 * 24 * time.Hour

// ErrInviteNotEligible means the user can't take a password: unknown,
// disabled, on an SSO-only tenant, or Entra-only (no password hash).
// Callers outside this package recognise it by its InviteNotEligible method.
var ErrInviteNotEligible error = inviteNotEligibleError{}

type inviteNotEligibleError struct{}

func (inviteNotEligibleError) Error() string {
	return "this user can't be sent a set-password link: they're disabled or sign in with Microsoft only"
}

func (inviteNotEligibleError) InviteNotEligible() bool { return true }

// SendInvite mints a set-password token for userID and emails it to the
// user. Any unused reset or invite links they already hold stop working,
// so only the newest email is live. Returns ErrInviteNotEligible when the
// user can't sign in with a password. With no SMTP host configured the
// email is logged instead of sent (dev), and nil is returned.
func (h *Handler) SendInvite(ctx context.Context, userID string) error {
	var (
		email        string
		fullName     string
		customerSlug string
		customerName string
		accentColor  string
	)
	err := h.store.AdminPool().QueryRow(ctx, `
		SELECT lower(u.email),
		       COALESCE(u.full_name, ''),
		       COALESCE(c.slug, ''),
		       COALESCE(c.display_name, c.name, ''),
		       COALESCE(c.accent_color, '')
		  FROM users u
		  LEFT JOIN customers c ON c.id = u.customer_id
		 WHERE u.id = $1
		   AND u.disabled_at IS NULL
		   AND u.password_hash IS NOT NULL
		   AND COALESCE(c.sso_required, false) = false
		   AND `+db.UserActiveSQL("u.customer_id"), userID).
		Scan(&email, &fullName, &customerSlug, &customerName, &accentColor)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrInviteNotEligible
	}
	if err != nil {
		return fmt.Errorf("invite: user lookup: %w", err)
	}

	token, err := mintResetToken()
	if err != nil {
		return fmt.Errorf("invite: token mint: %w", err)
	}
	tx, err := h.store.AdminPool().Begin(ctx)
	if err != nil {
		return fmt.Errorf("invite: begin: %w", err)
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, `
		UPDATE password_reset_tokens SET used_at = now()
		 WHERE user_id = $1 AND used_at IS NULL`, userID); err != nil {
		return fmt.Errorf("invite: retire old links: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO password_reset_tokens (user_id, token_hash, expires_at)
		VALUES ($1, $2, now() + $3::interval)`,
		userID, portalauth.HashToken(token), inviteTokenTTL.String()); err != nil {
		return fmt.Errorf("invite: token insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("invite: commit: %w", err)
	}

	link := fmt.Sprintf("%s/reset-password?token=%s&invite=1", h.resetOriginFor(customerSlug), token)
	ec := inviteEmailContext{
		Name:         fullName,
		Email:        email,
		CustomerName: customerName,
		Link:         link,
		TTL:          inviteTokenTTL,
		AccentColor:  accentColor,
	}
	subject := "Your M.A.R.C.U.S. account"
	if customerName != "" {
		subject = fmt.Sprintf("Your %s account on M.A.R.C.U.S.", customerName)
	}
	send := sendInviteEmail
	if h.inviteSend != nil {
		send = h.inviteSend
	}
	if err := send(ctx, h, email, subject, renderInviteHTML(ec), renderInviteText(ec)); err != nil {
		return fmt.Errorf("invite: send: %w", err)
	}
	h.log.Info("invite: email sent", "user_id", userID, "dry_run", h.smtp.Host == "")
	return nil
}

// inviteSender delivers an invite email; tests swap it to read the link.
type inviteSender func(ctx context.Context, h *Handler, to, subject, htmlBody, textBody string) error

func sendInviteEmail(ctx context.Context, h *Handler, to, subject, htmlBody, textBody string) error {
	return notify.SendHTMLEmail(ctx, h.smtp, []string{to}, nil, subject, htmlBody, textBody, h.log)
}

type inviteEmailContext struct {
	Name         string
	Email        string
	CustomerName string
	Link         string
	TTL          time.Duration
	AccentColor  string
}

func (c inviteEmailContext) where() string {
	if c.CustomerName != "" {
		return c.CustomerName + " on M.A.R.C.U.S."
	}
	return "M.A.R.C.U.S."
}

func (c inviteEmailContext) ttl() string {
	if c.TTL >= 24*time.Hour && c.TTL%(24*time.Hour) == 0 {
		days := int(c.TTL / (24 * time.Hour))
		if days == 1 {
			return "1 day"
		}
		return fmt.Sprintf("%d days", days)
	}
	return humanTTL(c.TTL)
}

func renderInviteText(c inviteEmailContext) string {
	greeting := "Hello,"
	if c.Name != "" {
		greeting = "Hello " + c.Name + ","
	}
	var b strings.Builder
	fmt.Fprintln(&b, greeting)
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "An account has been set up for you on %s.\n", c.where())
	fmt.Fprintf(&b, "You'll sign in with this email address: %s\n", c.Email)
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "To choose your password, open the link below within the next %s:\n", c.ttl())
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, c.Link)
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "If the link has expired, ask the person who set up your account to send a new one, or use \"Forgot password\" on the sign-in page.")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "If you weren't expecting this, you can ignore this email.")
	fmt.Fprintln(&b)
	fmt.Fprintln(&b, "— The M.A.R.C.U.S. team")
	return b.String()
}

func renderInviteHTML(c inviteEmailContext) string {
	greeting := "Hello,"
	if c.Name != "" {
		greeting = "Hello " + html.EscapeString(c.Name) + ","
	}
	accent := c.AccentColor
	if !isPlausibleHexColor(accent) {
		accent = "#0f172a"
	}
	link := html.EscapeString(c.Link)
	// Same layout as the reset email: inline styles, table layout.
	return `<!doctype html>
<html>
<body style="margin:0;padding:0;background:#f5f6fa;font-family:-apple-system,BlinkMacSystemFont,Segoe UI,Helvetica,Arial,sans-serif;color:#1f2937;">
  <table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f5f6fa;padding:32px 12px;">
    <tr><td align="center">
      <table role="presentation" width="560" cellpadding="0" cellspacing="0" style="max-width:560px;background:#ffffff;border-radius:12px;overflow:hidden;box-shadow:0 1px 3px rgba(15,23,42,0.06);">
        <tr><td style="padding:32px 32px 8px 32px;font-size:16px;line-height:1.6;">
          <p style="margin:0 0 16px 0;font-size:15px;color:#0f172a;">` + greeting + `</p>
          <p style="margin:0 0 16px 0;">An account has been set up for you on ` + html.EscapeString(c.where()) + `.</p>
          <p style="margin:0 0 16px 0;">You'll sign in with this email address: <strong>` + html.EscapeString(c.Email) + `</strong></p>
          <p style="margin:0 0 24px 0;">Click the button below to choose your password. This link expires in ` + c.ttl() + `.</p>
          <p style="margin:0 0 24px 0;">
            <a href="` + link + `" style="display:inline-block;padding:12px 22px;background:` + accent + `;color:#ffffff;text-decoration:none;border-radius:8px;font-weight:600;font-size:14px;">Set your password</a>
          </p>
          <p style="margin:0 0 8px 0;font-size:13px;color:#64748b;">Or copy this link into your browser:</p>
          <p style="margin:0 0 24px 0;font-size:12px;word-break:break-all;color:#334155;">` + link + `</p>
          <p style="margin:0 0 4px 0;font-size:13px;color:#64748b;">If the link has expired, ask the person who set up your account to send a new one, or use "Forgot password" on the sign-in page. If you weren't expecting this, you can ignore this email.</p>
        </td></tr>
        <tr><td style="padding:16px 32px 24px 32px;border-top:1px solid #e5e7eb;font-size:12px;color:#94a3b8;">
          Sent by the M.A.R.C.U.S. portal.
        </td></tr>
      </table>
    </td></tr>
  </table>
</body>
</html>`
}
