package portalapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/audit"
	"github.com/dloomes/av-bridge-cloud/internal/db"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"
)

// User CRUD for customer admins (and vendor admins acting as a customer via
// X-Customer-Scope). Every endpoint scopes by Principal.CustomerID so a
// customer admin can never touch another customer's users, and a vendor
// admin with no scope gets a 400.
//
// Users hold ROLES (multi-role, via user_roles) and an optional PHYSICAL
// SCOPE (a list of building_ids they're restricted to; empty = full
// tenant). users.role text is legacy — kept nullable + populated with a
// derived "primary role" name for display consumers, no longer
// authoritative for authz.

// requireCustomerScope confirms Principal has a CustomerID. Vendor admins
// without X-Customer-Scope hit this and get a 400 telling them to pick a
// customer first.
func (h *Handler) requireCustomerScope(w http.ResponseWriter, r *http.Request) (portalauth.Principal, bool) {
	p, ok := portalauth.From(r.Context())
	if !ok {
		writeErr(w, http.StatusUnauthorized, "no principal")
		return p, false
	}
	if p.CustomerID == "" {
		writeErr(w, http.StatusBadRequest, "customer scope required — vendor callers must set X-Customer-Scope")
		return p, false
	}
	return p, true
}

type userRow struct {
	ID                   string     `json:"id"`
	Email                string     `json:"email"`
	FullName             string     `json:"full_name,omitempty"`
	Role                 string     `json:"role"` // legacy — derived primary role for display
	RoleIDs              []string   `json:"role_ids"`
	RoleNames            []string   `json:"role_names"`
	EntraRoleIDs         []string   `json:"entra_role_ids"` // roles that come from Entra group mappings
	BuildingScopeIDs     []string   `json:"building_scope_ids"`
	BusinessUnitScopeIDs []string   `json:"business_unit_scope_ids"`
	RegionScopeIDs       []string   `json:"region_scope_ids"`
	LocationScopeIDs     []string   `json:"location_scope_ids"`
	RoomScopeIDs         []string   `json:"room_scope_ids"`
	Disabled             bool       `json:"disabled"`
	CreatedAt            *time.Time `json:"created_at,omitempty"`
	LastLoginAt          *time.Time `json:"last_login_at,omitempty"`
}

// ListUsers — GET /api/v1/users
// Any authenticated user in a tenant with view.users sees the roster.
// Aggregates roles + scope into arrays so the /users page needs one call.
func (h *Handler) ListUsers(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	rows, err := h.store.AdminPool().Query(r.Context(), `
		SELECT u.id::text, u.email, COALESCE(u.full_name,''),
		       (u.disabled_at IS NOT NULL), u.created_at, u.last_login_at,
		       COALESCE(u.role, ''),
		       COALESCE(array_agg(DISTINCT r.id::text) FILTER (WHERE r.id IS NOT NULL), '{}'),
		       COALESCE(array_agg(DISTINCT r.name)     FILTER (WHERE r.name IS NOT NULL), '{}'),
		       COALESCE(array_agg(DISTINCT r.id::text) FILTER (WHERE r.id IS NOT NULL AND ur.granted_by = 'entra'), '{}'),
		       COALESCE(u.building_scope_ids::text[], '{}'),
		       COALESCE(u.business_unit_scope_ids::text[], '{}'),
		       COALESCE(u.region_scope_ids::text[], '{}'),
		       COALESCE(u.location_scope_ids::text[], '{}'),
		       COALESCE(u.room_scope_ids::text[], '{}')
		  FROM users u
		  LEFT JOIN user_roles ur ON ur.user_id = u.id
		  LEFT JOIN roles r        ON r.id = ur.role_id
		 WHERE u.customer_id = $1
		 GROUP BY u.id
		 ORDER BY u.disabled_at NULLS FIRST, lower(u.email)`,
		p.CustomerID)
	if err != nil {
		h.log.Error("list users", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer rows.Close()
	// A restricted caller sees only users whose access lies inside theirs
	// (and themselves); see user_guards.go.
	var cov *scopeCoverage
	if caller := principalScope(p); !caller.Empty() {
		c, err := h.coverage(r.Context(), p.CustomerID, caller)
		if err != nil {
			h.log.Error("list users: coverage", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		cov = &c
	}
	out := []userRow{}
	for rows.Next() {
		var u userRow
		if err := rows.Scan(&u.ID, &u.Email, &u.FullName, &u.Disabled,
			&u.CreatedAt, &u.LastLoginAt, &u.Role,
			&u.RoleIDs, &u.RoleNames, &u.EntraRoleIDs, &u.BuildingScopeIDs,
			&u.BusinessUnitScopeIDs, &u.RegionScopeIDs, &u.LocationScopeIDs,
			&u.RoomScopeIDs); err != nil {
			h.log.Error("list users scan", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if cov != nil && u.ID != p.UserID && !cov.contains(db.Scope{
			BusinessUnits: u.BusinessUnitScopeIDs, Regions: u.RegionScopeIDs,
			Locations: u.LocationScopeIDs, Buildings: u.BuildingScopeIDs, Rooms: u.RoomScopeIDs,
		}) {
			continue
		}
		out = append(out, u)
	}
	writeJSON(w, http.StatusOK, out)
}

type createUserReq struct {
	Email                string   `json:"email"`
	Password             string   `json:"password"`
	// SendInvite emails the user a link to set their own password. With it
	// set, Password may be left empty.
	SendInvite           bool     `json:"send_invite,omitempty"`
	FullName             string   `json:"full_name,omitempty"`
	RoleIDs              []string `json:"role_ids"`
	BuildingScopeIDs     []string `json:"building_scope_ids,omitempty"`
	BusinessUnitScopeIDs []string `json:"business_unit_scope_ids,omitempty"`
	RegionScopeIDs       []string `json:"region_scope_ids,omitempty"`
	LocationScopeIDs     []string `json:"location_scope_ids,omitempty"`
	RoomScopeIDs         []string `json:"room_scope_ids,omitempty"`
}

// scope converts the request's scope fields to a db.Scope.
func (req createUserReq) scope() db.Scope {
	return db.Scope{
		BusinessUnits: req.BusinessUnitScopeIDs,
		Regions:       req.RegionScopeIDs,
		Locations:     req.LocationScopeIDs,
		Buildings:     req.BuildingScopeIDs,
		Rooms:         req.RoomScopeIDs,
	}
}

// errScopeChangeForbidden is returned when a restricted caller tries to set
// physical scope. The users table isn't itself scope-filtered, so without
// this a building-restricted admin could widen anyone's access — their own
// included. Only full-tenant admins (and vendor staff) may change scope.
const errScopeChangeForbidden = "only users with access to the whole tenant can change physical scope"

// CreateUser — POST /api/v1/users  (needs user.create)
func (h *Handler) CreateUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	var req createUserReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	req.Email = strings.ToLower(strings.TrimSpace(req.Email))
	if req.Email == "" {
		writeErr(w, http.StatusBadRequest, "email is required")
		return
	}
	if req.Password == "" && !req.SendInvite {
		writeErr(w, http.StatusBadRequest, "set a password or send an invite email")
		return
	}
	if req.SendInvite && h.inviter == nil {
		writeErr(w, http.StatusServiceUnavailable, "invite emails aren't set up on this server — set a password instead")
		return
	}
	if req.Password != "" && len(req.Password) < 12 {
		writeErr(w, http.StatusBadRequest, "password must be at least 12 characters")
		return
	}
	if len(req.RoleIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "at least one role is required")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	// SSO-only tenants can't take a locally-authored password. Reject
	// before the bcrypt work — no point burning CPU on a hash we'd throw
	// away. Users on those tenants get provisioned by Entra JIT on their
	// first sign-in instead.
	var ssoRequired bool
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT COALESCE(sso_required, false) FROM customers WHERE id = $1`, p.CustomerID,
	).Scan(&ssoRequired); err != nil {
		h.log.Error("create user: sso lookup", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if ssoRequired {
		writeErr(w, http.StatusForbidden,
			"local user creation is disabled for this tenant — users are provisioned on first Entra sign-in")
		return
	}

	// An invited user with no password gets a random one nobody knows, so
	// the account is password-capable (the set-password link needs that)
	// but can't be signed into until they choose their own.
	password := req.Password
	if password == "" {
		random, err := randomPassword()
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		password = random
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), 10)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	if err := h.validateRoleIDsInTenant(ctx, p.CustomerID, req.RoleIDs); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.guardAssignRoles(ctx, p, req.RoleIDs, nil); err != nil {
		writeGuardErr(w, h, err)
		return
	}
	// A restricted admin can't choose a scope; users they create inherit
	// the admin's own scope so they can never exceed it.
	if callerScope := principalScope(p); !callerScope.Empty() {
		if !req.scope().Empty() {
			writeErr(w, http.StatusForbidden, errScopeChangeForbidden)
			return
		}
		req.BusinessUnitScopeIDs = callerScope.BusinessUnits
		req.RegionScopeIDs = callerScope.Regions
		req.LocationScopeIDs = callerScope.Locations
		req.BuildingScopeIDs = callerScope.Buildings
		req.RoomScopeIDs = callerScope.Rooms
	}
	if err := h.validateScopeInTenant(ctx, p.CustomerID, req.scope()); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	primaryRole, err := h.derivePrimaryRoleName(ctx, p.CustomerID, req.RoleIDs)
	if err != nil {
		h.log.Error("derive primary role", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	tx, err := h.store.AdminPool().Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer tx.Rollback(ctx)

	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO users (email, password_hash, full_name, role, customer_id,
		                   building_scope_ids, business_unit_scope_ids,
		                   region_scope_ids, location_scope_ids, room_scope_ids)
		VALUES ($1, $2, NULLIF($3,''), NULLIF($4,''), $5,
		        NULLIF($6::uuid[], '{}'::uuid[]), NULLIF($7::uuid[], '{}'::uuid[]),
		        NULLIF($8::uuid[], '{}'::uuid[]), NULLIF($9::uuid[], '{}'::uuid[]), NULLIF($10::uuid[], '{}'::uuid[]))
		RETURNING id::text`,
		req.Email, string(hash), req.FullName, primaryRole, p.CustomerID,
		req.BuildingScopeIDs, req.BusinessUnitScopeIDs,
		req.RegionScopeIDs, req.LocationScopeIDs, req.RoomScopeIDs).Scan(&id); err != nil {
		if strings.Contains(err.Error(), "SQLSTATE 23505") {
			writeErr(w, http.StatusConflict, "a user with that email already exists in this tenant")
			return
		}
		h.log.Error("create user", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := assignRoles(ctx, tx, id, req.RoleIDs); err != nil {
		h.log.Error("create user: assign roles", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		h.log.Error("create user commit", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	_ = h.store.WithTenantScope(r.Context(), p.CustomerID, principalScope(p), func(tx pgx.Tx) error {
		return audit.Record(r.Context(), tx, p.CustomerID, stampActor(p, audit.Entry{
			Action: "user.create",
			TargetKind: "user", TargetID: id,
			After: mustJSON(map[string]any{
				"email":                    req.Email,
				"role_ids":                 req.RoleIDs,
				"building_scope_ids":       req.BuildingScopeIDs,
				"business_unit_scope_ids":  req.BusinessUnitScopeIDs,
				"region_scope_ids":         req.RegionScopeIDs,
				"location_scope_ids":       req.LocationScopeIDs,
				"room_scope_ids":           req.RoomScopeIDs,
				"full_name":                req.FullName,
				"send_invite":              req.SendInvite,
			}),
		}))
	})
	resp := map[string]any{"id": id}
	if req.SendInvite {
		// The user exists whatever happens here; a failed send is reported
		// so the admin can resend it from the users list.
		if err := h.sendInvite(r.Context(), p, id); err != nil {
			resp["invite_sent"] = false
			resp["invite_error"] = inviteErrMessage(err)
		} else {
			resp["invite_sent"] = true
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// InviteUser — POST /api/v1/users/{id}/invite  (needs user.reset_password)
//
// Emails the user a link to set their password. Any earlier reset or
// invite link they hold stops working. Their current password and
// sessions are left alone until they use the link.
func (h *Handler) InviteUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	if h.inviter == nil {
		writeErr(w, http.StatusServiceUnavailable, "invite emails aren't set up on this server")
		return
	}
	id := r.PathValue("id")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if err := h.guardManageUser(ctx, p, id); err != nil {
		writeGuardErr(w, h, err)
		return
	}
	var exists bool
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM users WHERE id = $1 AND customer_id = $2)`,
		id, p.CustomerID).Scan(&exists); err != nil {
		h.log.Error("invite user: lookup", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if !exists {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	if err := h.sendInvite(r.Context(), p, id); err != nil {
		status := http.StatusBadGateway
		if inviteNotEligible(err) {
			status = http.StatusConflict
		}
		writeErr(w, status, inviteErrMessage(err))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// sendInvite sends the invite email and audits it. Its own deadline: an
// SMTP round-trip can outlast the 5s database budget.
func (h *Handler) sendInvite(parent context.Context, p portalauth.Principal, userID string) error {
	ctx, cancel := context.WithTimeout(parent, 20*time.Second)
	defer cancel()
	if err := h.inviter.SendInvite(ctx, userID); err != nil {
		if !inviteNotEligible(err) {
			h.log.Error("invite user: send", "user_id", userID, "error", err)
		}
		return err
	}
	_ = h.store.WithTenantScope(parent, p.CustomerID, principalScope(p), func(tx pgx.Tx) error {
		return audit.Record(parent, tx, p.CustomerID, stampActor(p, audit.Entry{
			Action:     "user.invite",
			TargetKind: "user", TargetID: userID,
			After: mustJSON(map[string]any{"note": "set-password link emailed"}),
		}))
	})
	return nil
}

// inviteNotEligible reports whether the inviter refused because the user
// can't take a password (disabled, SSO-only tenant, Entra-only account).
func inviteNotEligible(err error) bool {
	var ne interface{ InviteNotEligible() bool }
	return errors.As(err, &ne) && ne.InviteNotEligible()
}

// randomPassword is a password nobody knows, for invited users who haven't
// chosen theirs yet.
func randomPassword() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func inviteErrMessage(err error) string {
	if inviteNotEligible(err) {
		return err.Error()
	}
	return "the invite email couldn't be sent — try again from the users list"
}

type updateUserReq struct {
	FullName             *string   `json:"full_name,omitempty"`
	RoleIDs              *[]string `json:"role_ids,omitempty"`
	BuildingScopeIDs     *[]string `json:"building_scope_ids,omitempty"`
	BusinessUnitScopeIDs *[]string `json:"business_unit_scope_ids,omitempty"`
	RegionScopeIDs       *[]string `json:"region_scope_ids,omitempty"`
	LocationScopeIDs     *[]string `json:"location_scope_ids,omitempty"`
	RoomScopeIDs         *[]string `json:"room_scope_ids,omitempty"`
	Disabled             *bool     `json:"disabled,omitempty"`
}

// changesScope reports whether the request touches any scope field.
func (req updateUserReq) changesScope() bool {
	return req.BuildingScopeIDs != nil || req.BusinessUnitScopeIDs != nil ||
		req.RegionScopeIDs != nil || req.LocationScopeIDs != nil || req.RoomScopeIDs != nil
}

// UpdateUser — PATCH /api/v1/users/{id}  (needs user.update)
func (h *Handler) UpdateUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	var req updateUserReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if req.RoleIDs != nil && len(*req.RoleIDs) == 0 {
		writeErr(w, http.StatusBadRequest, "role_ids cannot be empty — a user must hold at least one role")
		return
	}
	if req.Disabled != nil && *req.Disabled && id == p.UserID {
		writeErr(w, http.StatusBadRequest, "cannot disable yourself")
		return
	}
	if req.changesScope() && !principalScope(p).Empty() {
		writeErr(w, http.StatusForbidden, errScopeChangeForbidden)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := h.guardManageUser(ctx, p, id); err != nil {
		writeGuardErr(w, h, err)
		return
	}

	// Snapshot before-state for audit and to preserve unchanged fields.
	var before userRow
	if err := h.store.AdminPool().QueryRow(ctx, `
		SELECT id::text, email, COALESCE(full_name,''), COALESCE(role,''),
		       (disabled_at IS NOT NULL),
		       COALESCE(building_scope_ids::text[], '{}'),
		       COALESCE(business_unit_scope_ids::text[], '{}'),
		       COALESCE(region_scope_ids::text[], '{}'),
		       COALESCE(location_scope_ids::text[], '{}'),
		       COALESCE(room_scope_ids::text[], '{}')
		  FROM users
		 WHERE id = $1 AND customer_id = $2`,
		id, p.CustomerID).Scan(&before.ID, &before.Email, &before.FullName,
		&before.Role, &before.Disabled, &before.BuildingScopeIDs,
		&before.BusinessUnitScopeIDs, &before.RegionScopeIDs,
		&before.LocationScopeIDs, &before.RoomScopeIDs); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	if req.RoleIDs != nil {
		if err := h.validateRoleIDsInTenant(ctx, p.CustomerID, *req.RoleIDs); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
		current, err := h.currentRoleIDs(ctx, id)
		if err != nil {
			h.log.Error("update user: current roles", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if err := h.guardAssignRoles(ctx, p, *req.RoleIDs, current); err != nil {
			writeGuardErr(w, h, err)
			return
		}
	}

	// Compute target state so the write is single-shot.
	targetFullName := before.FullName
	targetDisabled := before.Disabled
	targetScope := before.BuildingScopeIDs
	targetBUScope := before.BusinessUnitScopeIDs
	targetRegionScope := before.RegionScopeIDs
	targetLocationScope := before.LocationScopeIDs
	targetRoomScope := before.RoomScopeIDs
	targetPrimaryRole := before.Role
	if req.FullName != nil {
		targetFullName = *req.FullName
	}
	if req.Disabled != nil {
		targetDisabled = *req.Disabled
	}
	if req.BuildingScopeIDs != nil {
		targetScope = *req.BuildingScopeIDs
	}
	if req.BusinessUnitScopeIDs != nil {
		targetBUScope = *req.BusinessUnitScopeIDs
	}
	if req.RegionScopeIDs != nil {
		targetRegionScope = *req.RegionScopeIDs
	}
	if req.LocationScopeIDs != nil {
		targetLocationScope = *req.LocationScopeIDs
	}
	if req.RoomScopeIDs != nil {
		targetRoomScope = *req.RoomScopeIDs
	}
	if req.changesScope() {
		if err := h.validateScopeInTenant(ctx, p.CustomerID, db.Scope{
			BusinessUnits: targetBUScope,
			Regions:       targetRegionScope,
			Locations:     targetLocationScope,
			Buildings:     targetScope,
			Rooms:         targetRoomScope,
		}); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.RoleIDs != nil {
		derived, err := h.derivePrimaryRoleName(ctx, p.CustomerID, *req.RoleIDs)
		if err != nil {
			h.log.Error("derive primary role", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		targetPrimaryRole = derived
	}

	tx, err := h.store.AdminPool().Begin(ctx)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		UPDATE users SET
		  full_name                = NULLIF($3,''),
		  role                     = NULLIF($4,''),
		  disabled_at              = CASE WHEN $5::bool THEN COALESCE(disabled_at, now()) ELSE NULL END,
		  building_scope_ids       = NULLIF($6::uuid[], '{}'::uuid[]),
		  business_unit_scope_ids  = NULLIF($7::uuid[], '{}'::uuid[]),
		  region_scope_ids         = NULLIF($8::uuid[], '{}'::uuid[]),
		  location_scope_ids       = NULLIF($9::uuid[], '{}'::uuid[]),
		  room_scope_ids           = NULLIF($10::uuid[], '{}'::uuid[])
		WHERE id = $1 AND customer_id = $2`,
		id, p.CustomerID, targetFullName, targetPrimaryRole, targetDisabled, targetScope, targetBUScope,
		targetRegionScope, targetLocationScope, targetRoomScope); err != nil {
		h.log.Error("update user", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	// Role change: remove roles no longer listed and add new ones, leaving
	// kept roles untouched. A kept role keeps its granted_by, so a role that
	// came from an Entra group still follows group membership at the next
	// sign-in; only roles added here are 'manual'. (Rewriting every row as
	// manual used to freeze Entra roles on whoever was edited.)
	if req.RoleIDs != nil {
		if _, err := tx.Exec(ctx,
			`DELETE FROM user_roles WHERE user_id = $1 AND role_id <> ALL($2::uuid[])`, id, *req.RoleIDs); err != nil {
			h.log.Error("update user: remove roles", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id) SELECT $1, unnest($2::uuid[]) ON CONFLICT DO NOTHING`,
			id, *req.RoleIDs); err != nil {
			h.log.Error("update user: add roles", "error", err)
			writeErr(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	if err := tx.Commit(ctx); err != nil {
		h.log.Error("update user commit", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	// If we just disabled someone, kill their live sessions.
	if req.Disabled != nil && *req.Disabled {
		_, _ = h.store.AdminPool().Exec(ctx,
			`UPDATE user_sessions SET revoked_at = now()
			  WHERE user_id = $1 AND revoked_at IS NULL`, id)
	}

	auditPayload := map[string]any{
		"full_name":                targetFullName,
		"disabled":                 targetDisabled,
		"building_scope_ids":       targetScope,
		"business_unit_scope_ids":  targetBUScope,
		"region_scope_ids":         targetRegionScope,
		"location_scope_ids":       targetLocationScope,
		"room_scope_ids":           targetRoomScope,
	}
	if req.RoleIDs != nil {
		auditPayload["role_ids"] = *req.RoleIDs
	}
	_ = h.store.WithTenantScope(r.Context(), p.CustomerID, principalScope(p), func(tx pgx.Tx) error {
		return audit.Record(r.Context(), tx, p.CustomerID, stampActor(p, audit.Entry{
			Action: "user.update",
			TargetKind: "user", TargetID: id,
			Before: mustJSON(before), After: mustJSON(auditPayload),
		}))
	})
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

type resetPasswordReq struct {
	NewPassword string `json:"new_password"`
}

// ResetUserPassword — POST /api/v1/users/{id}/reset-password  (needs user.reset_password)
//
// Admin-initiated password reset. Revokes every session the user has so
// their previous token dies immediately.
func (h *Handler) ResetUserPassword(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	var req resetPasswordReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid JSON")
		return
	}
	if len(req.NewPassword) < 12 {
		writeErr(w, http.StatusBadRequest, "new password must be at least 12 characters")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := h.guardManageUser(ctx, p, id); err != nil {
		writeGuardErr(w, h, err)
		return
	}

	// Refuse if the tenant has flipped SSO-only. Setting a password on a
	// user whose sign-in path is Entra-only just leaves inert bytes on
	// the row — better to reject explicitly so the admin doesn't think
	// they've done something useful.
	var ssoRequired bool
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT COALESCE(sso_required, false) FROM customers WHERE id = $1`, p.CustomerID,
	).Scan(&ssoRequired); err != nil {
		h.log.Error("reset password: sso lookup", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if ssoRequired {
		writeErr(w, http.StatusForbidden,
			"password reset is disabled for this tenant — users sign in with SSO")
		return
	}

	hash, err := bcrypt.GenerateFromPassword([]byte(req.NewPassword), 10)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}

	tag, err := h.store.AdminPool().Exec(ctx, `
		UPDATE users SET password_hash = $3
		 WHERE id = $1 AND customer_id = $2`,
		id, p.CustomerID, string(hash))
	if err != nil {
		h.log.Error("reset password", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if tag.RowsAffected() == 0 {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	_, _ = h.store.AdminPool().Exec(ctx,
		`UPDATE user_sessions SET revoked_at = now()
		  WHERE user_id = $1 AND revoked_at IS NULL`, id)

	_ = h.store.WithTenantScope(r.Context(), p.CustomerID, principalScope(p), func(tx pgx.Tx) error {
		return audit.Record(r.Context(), tx, p.CustomerID, stampActor(p, audit.Entry{
			Action: "user.reset_password",
			TargetKind: "user", TargetID: id,
			After: mustJSON(map[string]any{"note": "password reset by admin; sessions revoked"}),
		}))
	})
	w.WriteHeader(http.StatusNoContent)
}

// DeleteUser — DELETE /api/v1/users/{id}  (needs user.delete)
func (h *Handler) DeleteUser(w http.ResponseWriter, r *http.Request) {
	p, ok := h.requireCustomerScope(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if id == p.UserID {
		writeErr(w, http.StatusBadRequest, "cannot delete yourself")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	if err := h.guardManageUser(ctx, p, id); err != nil {
		writeGuardErr(w, h, err)
		return
	}

	var email, role string
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT email, COALESCE(role,'') FROM users WHERE id = $1 AND customer_id = $2`,
		id, p.CustomerID).Scan(&email, &role); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	if _, err := h.store.AdminPool().Exec(ctx,
		`DELETE FROM users WHERE id = $1 AND customer_id = $2`,
		id, p.CustomerID); err != nil {
		h.log.Error("delete user", "error", err)
		writeErr(w, http.StatusInternalServerError, "internal error")
		return
	}
	_ = h.store.WithTenantScope(r.Context(), p.CustomerID, principalScope(p), func(tx pgx.Tx) error {
		return audit.Record(r.Context(), tx, p.CustomerID, stampActor(p, audit.Entry{
			Action: "user.delete",
			TargetKind: "user", TargetID: id,
			Before: mustJSON(map[string]any{"email": email, "role": role}),
		}))
	})
	w.WriteHeader(http.StatusNoContent)
}

// ---- helpers ---------------------------------------------------------------

// validateRoleIDsInTenant confirms every id belongs to the caller's tenant.
// Returns nil on success or a user-facing 400 message on mismatch.
func (h *Handler) validateRoleIDsInTenant(ctx context.Context, customerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var count int
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT count(*)::int FROM roles WHERE customer_id = $1 AND id = ANY($2::uuid[])`,
		customerID, ids).Scan(&count); err != nil {
		return errors.New("could not validate roles")
	}
	if count != len(ids) {
		return errors.New("one or more role_ids don't belong to this tenant")
	}
	return nil
}

// validateScopeInTenant confirms every id at every level belongs to the
// caller's tenant — planting a foreign UUID is the one way to defeat the RLS
// scope policies, so this runs before any scope is written.
func (h *Handler) validateScopeInTenant(ctx context.Context, customerID string, sc db.Scope) error {
	if err := h.validateBusinessUnitIDsInTenant(ctx, customerID, sc.BusinessUnits); err != nil {
		return err
	}
	for _, lvl := range []struct {
		table, field string
		ids          []string
	}{
		{"regions", "region_scope_ids", sc.Regions},
		{"locations", "location_scope_ids", sc.Locations},
		{"buildings", "building_scope_ids", sc.Buildings},
		{"rooms", "room_scope_ids", sc.Rooms},
	} {
		if len(lvl.ids) == 0 {
			continue
		}
		var count int
		// Table name comes from the fixed list above, never from input.
		if err := h.store.AdminPool().QueryRow(ctx,
			`SELECT count(*)::int FROM `+lvl.table+` WHERE customer_id = $1 AND id = ANY($2::uuid[])`,
			customerID, lvl.ids).Scan(&count); err != nil {
			return errors.New("could not validate " + lvl.field)
		}
		if count != len(lvl.ids) {
			return errors.New("one or more " + lvl.field + " don't belong to this tenant")
		}
	}
	return nil
}

// validateBusinessUnitIDsInTenant confirms every id belongs to the caller's
// tenant. Empty input is a no-op — unscoped at BU level is the default.
// Also gates on the tenant flag: a caller cannot assign BU scope to a user
// while business_units_enabled is off (the RLS policies would still work
// but the intent is meaningless).
func (h *Handler) validateBusinessUnitIDsInTenant(ctx context.Context, customerID string, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	var enabled bool
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT business_units_enabled FROM customers WHERE id = $1`, customerID,
	).Scan(&enabled); err != nil {
		return errors.New("could not validate business units")
	}
	if !enabled {
		return errors.New("business units are not enabled for this tenant")
	}
	var count int
	if err := h.store.AdminPool().QueryRow(ctx,
		`SELECT count(*)::int FROM business_units WHERE customer_id = $1 AND id = ANY($2::uuid[])`,
		customerID, ids).Scan(&count); err != nil {
		return errors.New("could not validate business units")
	}
	if count != len(ids) {
		return errors.New("one or more business_unit_scope_ids don't belong to this tenant")
	}
	return nil
}

// derivePrimaryRoleName returns a "primary role" name for the legacy
// users.role column: the most privileged system-default role in the list,
// falling back to the first custom role's name if none are system defaults.
// The result is display-only — Slice 2's permission engine reads from
// user_roles, not this field. Order: admin > operator > viewer > (custom).
func (h *Handler) derivePrimaryRoleName(ctx context.Context, customerID string, roleIDs []string) (string, error) {
	if len(roleIDs) == 0 {
		return "", nil
	}
	rows, err := h.store.AdminPool().Query(ctx, `
		SELECT name, is_system_default
		  FROM roles
		 WHERE customer_id = $1 AND id = ANY($2::uuid[])`,
		customerID, roleIDs)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var hasAdmin, hasOperator, hasViewer bool
	var firstCustom string
	for rows.Next() {
		var name string
		var isDefault bool
		if err := rows.Scan(&name, &isDefault); err != nil {
			return "", err
		}
		if isDefault {
			switch name {
			case "admin":
				hasAdmin = true
			case "operator":
				hasOperator = true
			case "viewer":
				hasViewer = true
			}
		} else if firstCustom == "" {
			firstCustom = name
		}
	}
	switch {
	case hasAdmin:
		return "admin", nil
	case hasOperator:
		return "operator", nil
	case hasViewer:
		return "viewer", nil
	default:
		return firstCustom, nil
	}
}

// assignRoles inserts the user_roles rows for a given user. Caller supplies
// the tx so it runs alongside the users insert/update atomically.
func assignRoles(ctx context.Context, tx pgx.Tx, userID string, roleIDs []string) error {
	for _, rid := range roleIDs {
		if _, err := tx.Exec(ctx,
			`INSERT INTO user_roles (user_id, role_id) VALUES ($1, $2)`,
			userID, rid); err != nil {
			return err
		}
	}
	return nil
}
