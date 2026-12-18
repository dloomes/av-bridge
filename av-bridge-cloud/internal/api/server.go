package api

import (
	"bufio"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/dloomes/av-bridge-cloud/internal/maps"
	"github.com/dloomes/av-bridge-cloud/internal/portalapi"
	"github.com/dloomes/av-bridge-cloud/internal/portalauth"
	"github.com/dloomes/av-bridge-cloud/internal/pubapi"
	"github.com/dloomes/av-bridge-cloud/internal/wsfanout"
)

// PortalRoutes bundles the dependencies needed to mount the portal-facing read
// API. portal must be non-nil; resolver gates every /api/v1 route. WSHub is
// optional — when set, GET /ws/events is exposed for live device-event
// fan-out, gated by the same Resolver as the rest of /api/v1. EntraVendor and
// EntraCustomer are optional — when non-nil, their SSO authorize/callback
// routes are registered (they live outside the auth middleware since a
// pre-login user has no bearer token).
type PortalRoutes struct {
	Resolver      portalauth.Resolver
	Portal        *portalapi.Handler
	WSHub         *wsfanout.Hub
	EntraVendor   *portalapi.EntraVendorHandler
	EntraCustomer *portalapi.EntraCustomerHandler
	// Maps serves the self-hosted base map tiles and postcode lookup.
	// Optional; nil leaves the /api/v1/maps routes unregistered.
	Maps *maps.Handler
	// MapsResolver authenticates the /api/v1/maps routes. A map view makes
	// dozens of tile requests, so main wires a short-TTL caching wrapper
	// of Resolver here (portalauth.CachingResolver). Nil = Resolver.
	MapsResolver portalauth.Resolver
}

// BridgeCommandRoutes are the cloud-side endpoints the bridge polls for
// pending commands and posts results to. Both auth via HMAC over the body
// (same scheme as /ingest) — no portal token required.
type BridgeCommandRoutes struct {
	Poll   http.HandlerFunc
	Result http.HandlerFunc
	// UpdateStatus receives collector self-update reports.
	UpdateStatus http.HandlerFunc
}

// BridgeConfigRoutes wires the config-pull endpoints. GetConfig returns the
// device set for the requesting collector; PutConfig seeds it from the
// bridge's YAML on first run (refused once the collector already has devices,
// so portal edits aren't overwritten). HMAC-authenticated.
type BridgeConfigRoutes struct {
	GetConfig http.HandlerFunc
	PutConfig http.HandlerFunc
}

// PubAPIRoutes bundles the customer-facing programmatic API. Resolver
// gates every /pub/v1 route on a valid api_tokens row and attaches the
// token's Principal to ctx. Handler owns the read endpoints. Both may
// be nil — when the server starts without the public API wired, /pub
// routes are simply not registered.
type PubAPIRoutes struct {
	Resolver *pubapi.Resolver
	Handler  *pubapi.Handler
}

// PublicRoutes bundles endpoints that need to serve without auth: they run
// before a user has any credentials to hand over (branding on the sign-in
// page), as part of establishing new credentials (password reset), to
// redeem a vendor-issued break-glass link (magic-link consume), or to
// redeem a pre-provisioned collector enrollment token from an on-site
// install script. Nil fields skip registration. All are intentionally
// under /public/*.
type PublicRoutes struct {
	Branding                 http.HandlerFunc
	PasswordResetRequest     http.HandlerFunc
	PasswordResetComplete    http.HandlerFunc
	MagicLinkConsume         http.HandlerFunc
	CollectorEnroll          http.HandlerFunc
	CollectorInstallScript   http.HandlerFunc
	CollectorInstallScriptPS http.HandlerFunc
	ListDownloads            http.HandlerFunc
	ServeDownload            http.HandlerFunc
	RoadmapShared            http.HandlerFunc
}

// RemoteAccessRoutes wires remote access (internal/remote): collectors'
// tunnels on GET /bridge/tunnel, and every request on a session address
// (<label>.<access domain>), which Sessions answers before any route.
// Nil skips both.
type RemoteAccessRoutes struct {
	Tunnel   http.HandlerFunc
	Sessions interface {
		http.Handler
		IsAccessHost(host string) bool
	}
}

// NewServer wires the routes. Go 1.22 method-aware patterns keep us dependency-free.
// adminCollectors may be nil — registration endpoints are off when no ADMIN_API_TOKEN
// is configured. portal may be nil — read API is off when no POC_PORTAL_TOKEN is set.
// bridgeCommands wires POST /bridge/poll and POST /bridge/commands/{id}/result.
func NewServer(addr string, ingest, adminCollectors http.Handler, portal *PortalRoutes, pubAPI *PubAPIRoutes, bridgeCommands BridgeCommandRoutes, bridgeConfig BridgeConfigRoutes, public PublicRoutes, remoteAccess *RemoteAccessRoutes, log *slog.Logger) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.Handle("POST /ingest", ingest)
	if adminCollectors != nil {
		mux.Handle("POST /admin/collectors", adminCollectors)
	}

	// Unauthenticated public endpoints. Kept as a separate group so a review
	// of this file surfaces them in one place — everything under /public/*
	// is intentionally readable without a token.
	if public.Branding != nil {
		mux.Handle("GET /public/branding", public.Branding)
	}
	if public.PasswordResetRequest != nil {
		mux.Handle("POST /public/password-reset/request", public.PasswordResetRequest)
	}
	if public.PasswordResetComplete != nil {
		mux.Handle("POST /public/password-reset/complete", public.PasswordResetComplete)
	}
	if public.MagicLinkConsume != nil {
		mux.Handle("GET /public/magic-link/consume", public.MagicLinkConsume)
	}
	if public.CollectorEnroll != nil {
		mux.Handle("POST /public/collectors/enroll", public.CollectorEnroll)
	}
	if public.CollectorInstallScript != nil {
		mux.Handle("GET /public/collectors/install.sh", public.CollectorInstallScript)
	}
	if public.CollectorInstallScriptPS != nil {
		mux.Handle("GET /public/collectors/install.ps1", public.CollectorInstallScriptPS)
	}
	if public.ListDownloads != nil {
		mux.Handle("GET /public/downloads", public.ListDownloads)
	}
	if public.ServeDownload != nil {
		mux.Handle("GET /public/downloads/{key}", public.ServeDownload)
	}
	if public.RoadmapShared != nil {
		// Roadmap share link: the token is the credential. Rate-limited per
		// IP in the handler.
		mux.Handle("GET /public/roadmap/{token}", public.RoadmapShared)
	}

	if portal != nil {
		// wrap: any authenticated portal user — used for /whoami and the
		// auth self-service endpoints (logout, change-password) where the
		// caller just needs a valid session.
		//
		// wrapPerm: authenticated + the named permission granted (via role
		// membership on the calling tenant). Vendor callers bypass the
		// permission check by design — HasPermission short-circuits on
		// IsVendor in portalauth/middleware.go.
		wrap := func(h http.HandlerFunc) http.Handler {
			return portalauth.Middleware(portal.Resolver, h)
		}
		wrapPerm := func(perm string, h http.HandlerFunc) http.Handler {
			return portalauth.Middleware(portal.Resolver, portalauth.RequirePermission(perm)(h))
		}

		// Login is intentionally OUTSIDE the auth middleware — a fresh user
		// has no token yet. Logout accepts a token but tolerates an
		// unauthenticated caller (idempotent 204) so it can be a "clear my
		// session server-side" call even after the token expired.
		mux.Handle("POST /api/v1/auth/login", http.HandlerFunc(portal.Portal.Login))
		mux.Handle("POST /api/v1/auth/logout", http.HandlerFunc(portal.Portal.Logout))
		mux.Handle("POST /api/v1/auth/change-password", wrap(portal.Portal.ChangePassword))

		// Entra ID vendor SSO. Also outside auth middleware — the callback
		// establishes the session, it can't require one. Registered only
		// when config is present; the nil-check keeps deploys without
		// Entra credentials from exposing broken routes.
		if portal.EntraVendor != nil {
			mux.Handle("GET /api/v1/auth/entra/vendor/authorize", http.HandlerFunc(portal.EntraVendor.Authorize))
			mux.Handle("GET /api/v1/auth/entra/vendor/callback", http.HandlerFunc(portal.EntraVendor.Callback))
		}
		if portal.EntraCustomer != nil {
			mux.Handle("GET /api/v1/auth/entra/customer/authorize", http.HandlerFunc(portal.EntraCustomer.Authorize))
			mux.Handle("GET /api/v1/auth/entra/customer/callback", http.HandlerFunc(portal.EntraCustomer.Callback))
		}

		// Whoami is any authenticated user — no specific permission needed
		// (it returns the caller's own identity + effective permissions).
		mux.Handle("GET /api/v1/whoami", wrap(portal.Portal.Whoami))
		// Preference update — any authenticated user can flip their own
		// landing_page. Same auth stance as whoami.
		mux.Handle("PATCH /api/v1/me/preferences", wrap(portal.Portal.UpdateMyPreferences))
		// Product roadmap: any signed-in principal except a display link
		// (checked in the handler).
		mux.Handle("GET /api/v1/roadmap", wrap(portal.Portal.Roadmap))
		// Roadmap editor APIs, share links included: Involve users only, and
		// the handlers further require users.roadmap_editor (roadmap.CanEdit).
		for _, rt := range portal.Portal.RoadmapEditorRoutes() {
			mux.Handle(rt.Pattern, portalauth.Middleware(portal.Resolver, portalauth.RequireVendor(rt.Handler)))
		}

		// Vendor cross-tenant endpoints. Two tiers:
		//   * RequireVendor       — any vendor role (admin/operator/viewer).
		//                          Reads only: helpdesk customer list, overview,
		//                          helpdesk user list.
		//   * RequireVendorAdmin  — vendor role must be admin. Writes only:
		//                          customer CRUD, helpdesk user edit/delete,
		//                          magic-link mint.
		// Rationale: an operator or viewer helpdesk user can browse the
		// helpdesk surface but can't reshape it — that stays admin-only.
		mux.Handle("GET /api/v1/helpdesk/customers",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendor(http.HandlerFunc(portal.Portal.HelpdeskListCustomers))))
		mux.Handle("GET /api/v1/helpdesk/overview",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendor(http.HandlerFunc(portal.Portal.HelpdeskOverview))))
		mux.Handle("POST /api/v1/helpdesk/customers",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskCreateCustomer))))
		mux.Handle("PATCH /api/v1/helpdesk/customers/{id}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskUpdateCustomer))))

		// Vendor-tenant user management (M3.1). Same-shape endpoints as
		// the customer /users CRUD but scoped to the single vendor
		// tenant. No POST — new vendor users are only provisioned via
		// Entra JIT (see entra.go). Reads are RequireVendor; writes are
		// RequireVendorAdmin so an operator can see helpdesk users but
		// not promote/demote/delete them.
		mux.Handle("GET /api/v1/helpdesk/users",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendor(http.HandlerFunc(portal.Portal.HelpdeskListUsers))))
		mux.Handle("PATCH /api/v1/helpdesk/users/{id}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskUpdateUser))))
		mux.Handle("DELETE /api/v1/helpdesk/users/{id}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskDeleteUser))))
		mux.Handle("POST /api/v1/helpdesk/users/{id}/magic-link",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.IssueVendorMagicLink))))
		mux.Handle("POST /api/v1/helpdesk/privacy/access-export",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskAccessExport))))
		mux.Handle("POST /api/v1/helpdesk/privacy/erase",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.HelpdeskPrivacyErase))))

		// Customer offboarding (GDPR): start the 30-day countdown to
		// deletion, cancel it, download the customer's whole dataset, and
		// the deletion certificates. Vendor admins only — the export holds
		// everything. The certificate route captures the last segment
		// ("{id}.csv"); a wildcard can't share a segment with ".csv".
		mux.Handle("POST /api/v1/helpdesk/customers/{id}/offboard",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.OffboardCustomer))))
		mux.Handle("POST /api/v1/helpdesk/customers/{id}/cancel-offboarding",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.CancelOffboarding))))
		mux.Handle("GET /api/v1/helpdesk/customers/{id}/export.zip",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.ExportCustomer))))
		mux.Handle("GET /api/v1/helpdesk/deletions",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.ListDeletions))))
		mux.Handle("GET /api/v1/helpdesk/deletions/{file}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.DeletionCertificate))))

		// Vendor-side toggle for the Business Unit feature flag on a
		// customer. See portalapi.SetCustomerBusinessUnitsEnabled for
		// the semantics — disable is safe (data preserved).
		mux.Handle("POST /api/v1/admin/customers/{id}/business-units-enabled",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.SetCustomerBusinessUnitsEnabled))))

		// Dashboard-level reads. view.dashboard covers the shape of the
		// portal's main pages: fleet status, device list + detail + live
		// telemetry, event stream, alerts feed, and the physical-hierarchy
		// listings the sidebar uses to render its location tree.
		mux.Handle("GET /api/v1/status", wrapPerm(portalauth.PermViewDashboard, portal.Portal.Status))
		mux.Handle("GET /api/v1/collectors", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListCollectors))
		mux.Handle("GET /api/v1/collectors/{id}/logs", wrapPerm(portalauth.PermViewCollectorLogs, portal.Portal.ListCollectorLogs))
		// Pre-provisioning + enrollment (collector-enroll v1). Gated by
		// collector.crud — customer admins get it out of the box, vendor
		// bypass rides the standard middleware path.
		mux.Handle("POST /api/v1/collectors", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.CreateCollector))
		mux.Handle("POST /api/v1/collectors/{id}/enrollment-token", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.ReissueCollectorEnrollmentToken))
		mux.Handle("PATCH /api/v1/collectors/{id}", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.UpdateCollector))
		mux.Handle("DELETE /api/v1/collectors/{id}", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.DeleteCollector))
		mux.Handle("POST /api/v1/collectors/{id}/replace", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.ReplaceCollector))
		mux.Handle("POST /api/v1/collectors/{id}/make-active", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.MakeCollectorActive))
		mux.Handle("POST /api/v1/collectors/{id}/update", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.RequestCollectorUpdate))
		mux.Handle("POST /api/v1/collectors/update-all", wrapPerm(portalauth.PermCollectorCRUD, portal.Portal.RequestAllCollectorUpdates))
		mux.Handle("GET /api/v1/devices", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListDevices))
		mux.Handle("GET /api/v1/devices/{id}", wrapPerm(portalauth.PermViewDashboard, portal.Portal.GetDevice))
		mux.Handle("GET /api/v1/devices/{id}/telemetry", wrapPerm(portalauth.PermViewDashboard, portal.Portal.GetTelemetry))
		mux.Handle("GET /api/v1/devices/{id}/telemetry/history", wrapPerm(portalauth.PermViewDashboard, portal.Portal.TelemetryHistory))
		mux.Handle("GET /api/v1/devices/{id}/events", wrapPerm(portalauth.PermViewDashboard, portal.Portal.DeviceEvents))
		mux.Handle("GET /api/v1/events", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListEvents))
		mux.Handle("GET /api/v1/alerts", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListAlerts))
		mux.Handle("GET /api/v1/alerts/summary", wrapPerm(portalauth.PermViewDashboard, portal.Portal.AlertsSummary))
		mux.Handle("GET /api/v1/regions", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListRegions))
		mux.Handle("GET /api/v1/locations", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListLocations))
		mux.Handle("GET /api/v1/buildings", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListBuildings))
		// Self-hosted maps: the base map's vector tiles (MapLibre adds the
		// bearer header via transformRequest) and GB postcode lookup for
		// the location form. Same gate as the map they feed.
		if portal.Maps != nil {
			mapsResolver := portal.MapsResolver
			if mapsResolver == nil {
				mapsResolver = portal.Resolver
			}
			wrapMaps := func(h http.HandlerFunc) http.Handler {
				return portalauth.Middleware(mapsResolver, portalauth.RequirePermission(portalauth.PermViewDashboard)(h))
			}
			mux.Handle("GET /api/v1/maps/tiles.json", wrapMaps(portal.Maps.TileJSON))
			mux.Handle("GET /api/v1/maps/tiles/{z}/{x}/{file}", wrapMaps(portal.Maps.Tile))
			mux.Handle("GET /api/v1/maps/postcode", wrapMaps(portal.Maps.Postcode))
		}
		mux.Handle("GET /api/v1/rooms", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListRooms))
		mux.Handle("GET /api/v1/adapters", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListAdapters))
		// Adapter library: customers read their enabled adapters; only
		// Involve users may switch one on or off (403 in the handler).
		mux.Handle("GET /api/v1/adapter-library", wrapPerm(portalauth.PermViewDashboard, portal.Portal.GetAdapterLibrary))
		mux.Handle("PUT /api/v1/adapter-library/{adapter_id}", wrap(portal.Portal.SetAdapterEnabled))
		mux.Handle("GET /api/v1/commands/{id}", wrapPerm(portalauth.PermViewDashboard, portal.Portal.GetCommand))
		if portal.WSHub != nil {
			mux.Handle("GET /ws/events",
				portalauth.Middleware(portal.Resolver,
					portalauth.RequirePermission(portalauth.PermViewDashboard)(http.HandlerFunc(portal.WSHub.ServeHTTP))))
		}

		// Category-specific reads — each gated by its matching view.* key.
		mux.Handle("GET /api/v1/audit", wrapPerm(portalauth.PermViewAudit, portal.Portal.ListAudit))
		// Dashboards — personal ones need only view.dashboard; publishing
		// and changing shared ones is checked in the handlers
		// (dashboard.share).
		mux.Handle("GET /api/v1/dashboards", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListDashboards))
		mux.Handle("POST /api/v1/dashboards", wrapPerm(portalauth.PermViewDashboard, portal.Portal.CreateDashboard))
		mux.Handle("GET /api/v1/dashboards/{id}", wrapPerm(portalauth.PermViewDashboard, portal.Portal.GetDashboard))
		mux.Handle("PUT /api/v1/dashboards/{id}", wrapPerm(portalauth.PermViewDashboard, portal.Portal.UpdateDashboard))
		mux.Handle("DELETE /api/v1/dashboards/{id}", wrapPerm(portalauth.PermViewDashboard, portal.Portal.DeleteDashboard))
		// Display links — wall screens showing shared dashboards with no
		// one signed in (portalauth.DisplayResolver).
		mux.Handle("GET /api/v1/display-links", wrapPerm(portalauth.PermDashboardShare, portal.Portal.ListDisplayLinks))
		mux.Handle("POST /api/v1/display-links", wrapPerm(portalauth.PermDashboardShare, portal.Portal.CreateDisplayLink))
		mux.Handle("DELETE /api/v1/display-links/{id}", wrapPerm(portalauth.PermDashboardShare, portal.Portal.RevokeDisplayLink))
		mux.Handle("GET /api/v1/display", wrapPerm(portalauth.PermViewDashboard, portal.Portal.CurrentDisplay))
		mux.Handle("GET /api/v1/rooms/in-use", wrapPerm(portalauth.PermViewDashboard, portal.Portal.RoomsInUse))
		mux.Handle("GET /api/v1/reports/device-uptime", wrapPerm(portalauth.PermViewReports, portal.Portal.DeviceUptimeReport))
		mux.Handle("GET /api/v1/reports/device-events", wrapPerm(portalauth.PermViewReports, portal.Portal.DeviceEventsReport))
		mux.Handle("GET /api/v1/reports/warranty", wrapPerm(portalauth.PermViewReports, portal.Portal.WarrantyReport))
		mux.Handle("GET /api/v1/reports/room-usage", wrapPerm(portalauth.PermViewReports, portal.Portal.RoomUsageReport))
		mux.Handle("GET /api/v1/reports/power", wrapPerm(portalauth.PermViewReports, portal.Portal.PowerReport))
		mux.Handle("GET /api/v1/firmware", wrapPerm(portalauth.PermViewFirmware, portal.Portal.FirmwareSummary))
		mux.Handle("GET /api/v1/firmware/targets", wrapPerm(portalauth.PermViewFirmware, portal.Portal.ListFirmwareTargets))
		mux.Handle("GET /api/v1/notifications/channels", wrapPerm(portalauth.PermViewNotifications, portal.Portal.ListNotificationChannels))
		mux.Handle("GET /api/v1/users", wrapPerm(portalauth.PermViewUsers, portal.Portal.ListUsers))
		mux.Handle("GET /api/v1/roles", wrapPerm(portalauth.PermViewUsers, portal.Portal.ListRoles))
		mux.Handle("GET /api/v1/roles/{id}", wrapPerm(portalauth.PermViewUsers, portal.Portal.GetRole))

		// Entra group → role mappings (M3). Customer-scoped: gated by
		// role_mapping.manage. Reads share the same gate — the mapping
		// table is admin ops surface, not something we want random tenant
		// users browsing. Vendor cross-tenant editing rides X-Customer-Scope
		// + the vendor-bypass rule the middleware already applies.
		mux.Handle("GET /api/v1/role-mappings", wrapPerm(portalauth.PermRoleMappingManage, portal.Portal.ListCustomerRoleMappings))
		mux.Handle("POST /api/v1/role-mappings", wrapPerm(portalauth.PermRoleMappingManage, portal.Portal.CreateCustomerRoleMapping))
		mux.Handle("PATCH /api/v1/role-mappings/{id}", wrapPerm(portalauth.PermRoleMappingManage, portal.Portal.UpdateCustomerRoleMapping))
		mux.Handle("DELETE /api/v1/role-mappings/{id}", wrapPerm(portalauth.PermRoleMappingManage, portal.Portal.DeleteCustomerRoleMapping))

		// Vendor-scoped role mappings — the vendor tenant has no
		// per-tenant roles table so only the helpdesk configures these.
		// List is any vendor role (so operators/viewers can see who's
		// mapped to what); writes are admin-only because they change
		// who gets what role at next Entra sign-in.
		mux.Handle("GET /api/v1/vendor-role-mappings",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendor(http.HandlerFunc(portal.Portal.ListVendorRoleMappings))))
		mux.Handle("POST /api/v1/vendor-role-mappings",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.CreateVendorRoleMapping))))
		mux.Handle("PATCH /api/v1/vendor-role-mappings/{id}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.UpdateVendorRoleMapping))))
		mux.Handle("DELETE /api/v1/vendor-role-mappings/{id}",
			portalauth.Middleware(portal.Resolver,
				portalauth.RequireVendorAdmin(http.HandlerFunc(portal.Portal.DeleteVendorRoleMapping))))

		// Tenant branding — reads are open to any authed user (the portal
		// needs the logo/colours for the current tenant to render), writes
		// gate on branding.update. Vendor cross-tenant editing rides the
		// same PATCH via X-Customer-Scope + vendor-bypass on the permission
		// check, so no separate /helpdesk endpoint is needed.
		mux.Handle("GET /api/v1/branding", wrap(portal.Portal.GetBranding))
		mux.Handle("PATCH /api/v1/branding", wrapPerm(portalauth.PermBrandingUpdate, portal.Portal.UpdateBranding))

		// Assets (CMDB). view.assets covers list + detail so operators and
		// viewers can browse inventory; asset.crud gates writes for admins
		// (or custom roles). Physical scope is enforced by the RESTRICTIVE
		// RLS policy in migration 0022 — nothing to repeat here.
		mux.Handle("GET /api/v1/assets", wrapPerm(portalauth.PermViewAssets, portal.Portal.ListAssets))
		mux.Handle("GET /api/v1/assets/{id}", wrapPerm(portalauth.PermViewAssets, portal.Portal.GetAsset))
		mux.Handle("POST /api/v1/assets", wrapPerm(portalauth.PermAssetCRUD, portal.Portal.CreateAsset))
		mux.Handle("PATCH /api/v1/assets/{id}", wrapPerm(portalauth.PermAssetCRUD, portal.Portal.UpdateAsset))
		mux.Handle("DELETE /api/v1/assets/{id}", wrapPerm(portalauth.PermAssetCRUD, portal.Portal.DeleteAsset))
		// CSV round-trip. Export is a plain read — anyone with view.assets
		// gets the current fleet; RLS applies. Import mutates so it gates
		// on asset.crud.
		mux.Handle("GET /api/v1/assets/export.csv", wrapPerm(portalauth.PermViewAssets, portal.Portal.ExportAssets))
		mux.Handle("POST /api/v1/assets/import", wrapPerm(portalauth.PermAssetCRUD, portal.Portal.ImportAssets))

		// Nightly Room Readiness — schedule CRUD. Slice 1 exposes only the
		// customer-level schedule row; room overrides and routine CRUD land
		// in subsequent slices. GET auto-provisions defaults so the portal
		// never needs a "create" step.
		mux.Handle("GET /api/v1/nightly/schedule", wrapPerm(portalauth.PermNightlyView, portal.Portal.GetNightlySchedule))
		mux.Handle("PATCH /api/v1/nightly/schedule", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateNightlySchedule))
		// Per-room overrides — slice 2A. GET lists rooms + effective
		// schedule (COALESCE'd against customer default); PATCH upserts an
		// override with explicit-null-clears semantics; DELETE removes the
		// row entirely so the room reverts to inheriting.
		mux.Handle("GET /api/v1/nightly/rooms", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListNightlyRooms))
		mux.Handle("PATCH /api/v1/nightly/rooms/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateRoomOverride))
		mux.Handle("DELETE /api/v1/nightly/rooms/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.DeleteRoomOverride))
		// One-off dates: closed days and open days with their own times.
		mux.Handle("GET /api/v1/nightly/dates", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListScheduleDates))
		mux.Handle("POST /api/v1/nightly/dates", wrapPerm(portalauth.PermNightlyManage, portal.Portal.CreateScheduleDate))
		mux.Handle("DELETE /api/v1/nightly/dates/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.DeleteScheduleDate))
		// FR39 quick "room in use tonight" defer — operators can use this
		// without needing the full nightly.manage grant.
		mux.Handle("POST /api/v1/nightly/rooms/{id}/defer-tonight", wrapPerm(portalauth.PermNightlyDefer, portal.Portal.DeferTonight))
		// Readiness checks — the routine half of Room Readiness, on its own
		// schedule, separate from the power schedule above.
		mux.Handle("GET /api/v1/readiness/schedule", wrapPerm(portalauth.PermNightlyView, portal.Portal.GetReadinessSchedule))
		mux.Handle("PATCH /api/v1/readiness/schedule", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateReadinessSchedule))
		mux.Handle("GET /api/v1/readiness/rooms", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListReadinessRooms))
		mux.Handle("PATCH /api/v1/readiness/rooms/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateReadinessRoom))
		mux.Handle("DELETE /api/v1/readiness/rooms/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.ResetReadinessRoom))
		// Readiness checks by room tag (migration 0071), and the tags'
		// priority order for rooms with several.
		mux.Handle("GET /api/v1/readiness/tags", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListReadinessTags))
		mux.Handle("PATCH /api/v1/readiness/tags/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateReadinessTag))
		mux.Handle("DELETE /api/v1/readiness/tags/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.ResetReadinessTag))
		mux.Handle("PUT /api/v1/readiness/tag-order", wrapPerm(portalauth.PermNightlyManage, portal.Portal.SetReadinessTagOrder))
		// The power schedule by room tag (migration 0072); same tag order.
		mux.Handle("GET /api/v1/nightly/tags", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListPowerTags))
		mux.Handle("PATCH /api/v1/nightly/tags/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdatePowerTag))
		mux.Handle("DELETE /api/v1/nightly/tags/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.ResetPowerTag))
		// Test routines — slice 2B. Read gated on nightly.view (viewers
		// can browse existing routines); writes on nightly.manage.
		mux.Handle("GET /api/v1/nightly/routines", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListNightlyRoutines))
		mux.Handle("GET /api/v1/nightly/routines/{id}", wrapPerm(portalauth.PermNightlyView, portal.Portal.GetNightlyRoutine))
		mux.Handle("POST /api/v1/nightly/routines", wrapPerm(portalauth.PermNightlyManage, portal.Portal.CreateNightlyRoutine))
		mux.Handle("PATCH /api/v1/nightly/routines/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.UpdateNightlyRoutine))
		mux.Handle("DELETE /api/v1/nightly/routines/{id}", wrapPerm(portalauth.PermNightlyManage, portal.Portal.DeleteNightlyRoutine))
		// Run history — slice 4. Read only; the scheduler is the writer.
		mux.Handle("GET /api/v1/nightly/runs", wrapPerm(portalauth.PermNightlyView, portal.Portal.ListNightlyRuns))
		mux.Handle("GET /api/v1/nightly/runs/export.csv", wrapPerm(portalauth.PermNightlyView, portal.Portal.ExportNightlyRuns))
		mux.Handle("GET /api/v1/nightly/runs/{id}", wrapPerm(portalauth.PermNightlyView, portal.Portal.GetNightlyRun))
		// Morning digest — slice 5. The goroutine sends automatically; this
		// endpoint lets an operator trigger a preview send on demand.
		mux.Handle("POST /api/v1/nightly/digest/send-now", wrapPerm(portalauth.PermNightlyManage, portal.Portal.SendNightlyDigest))
		// Ad-hoc routine trigger — Phase B slice 1. Runs the routine
		// against the chosen room immediately, skipping the power-cycle
		// preamble. Body accepts an optional {routine_id} override for
		// "test this routine against this room" from the editor.
		mux.Handle("POST /api/v1/nightly/rooms/{id}/run-now", wrapPerm(portalauth.PermNightlyManage, portal.Portal.SendRoutineRunNow))

		// User CRUD — every write is a distinct permission so a custom role
		// can, e.g., grant create-and-update but not delete-and-reset.
		mux.Handle("POST /api/v1/users", wrapPerm(portalauth.PermUserCreate, portal.Portal.CreateUser))
		mux.Handle("PATCH /api/v1/users/{id}", wrapPerm(portalauth.PermUserUpdate, portal.Portal.UpdateUser))
		mux.Handle("POST /api/v1/users/{id}/reset-password", wrapPerm(portalauth.PermUserResetPassword, portal.Portal.ResetUserPassword))
		mux.Handle("POST /api/v1/users/{id}/invite", wrapPerm(portalauth.PermUserResetPassword, portal.Portal.InviteUser))
		// M4.1 break-glass. Vendor-only enforcement lives inside the
		// handler because we want to reuse the /users route path (it
		// composes with X-Customer-Scope and the customer-user CRUD
		// permissions). Non-vendor callers get a 403 with a clear
		// "vendor helpdesk only" message.
		mux.Handle("POST /api/v1/users/{id}/magic-link",
			portalauth.Middleware(portal.Resolver, http.HandlerFunc(portal.Portal.IssueCustomerMagicLink)))
		mux.Handle("DELETE /api/v1/users/{id}", wrapPerm(portalauth.PermUserDelete, portal.Portal.DeleteUser))
		// GDPR data requests: access export (ZIP of a person's data).
		mux.Handle("POST /api/v1/privacy/access-export", wrapPerm(portalauth.PermPrivacyManage, portal.Portal.AccessExport))
		// GDPR data requests: erasure (anonymise a person; dry_run previews).
		mux.Handle("POST /api/v1/privacy/erase", wrapPerm(portalauth.PermPrivacyManage, portal.Portal.PrivacyErase))

		// Role catalogue writes — single role.crud permission covers all
		// three. System-default protection is enforced by the handlers.
		mux.Handle("POST /api/v1/roles", wrapPerm(portalauth.PermRoleCRUD, portal.Portal.CreateRole))
		mux.Handle("PATCH /api/v1/roles/{id}", wrapPerm(portalauth.PermRoleCRUD, portal.Portal.UpdateRole))
		mux.Handle("DELETE /api/v1/roles/{id}", wrapPerm(portalauth.PermRoleCRUD, portal.Portal.DeleteRole))

		// Device CRUD.
		mux.Handle("POST /api/v1/devices", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.CreateDevice))
		mux.Handle("POST /api/v1/devices/move", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.MoveDevices))
		mux.Handle("PATCH /api/v1/devices/{id}", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.UpdateDevice))
		mux.Handle("DELETE /api/v1/devices/{id}", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.DeleteDevice))

		// Remote access — a device's web interface, relayed through its
		// collector. Starting, listing and ending sessions share one
		// permission (administrators by default).
		mux.Handle("POST /api/v1/devices/{id}/remote-sessions", wrapPerm(portalauth.PermDeviceRemoteAccess, portal.Portal.StartRemoteSession))
		mux.Handle("GET /api/v1/remote-sessions", wrapPerm(portalauth.PermDeviceRemoteAccess, portal.Portal.ListRemoteSessions))
		mux.Handle("DELETE /api/v1/remote-sessions/{id}", wrapPerm(portalauth.PermDeviceRemoteAccess, portal.Portal.EndRemoteSession))

		// Physical hierarchy CRUD — single permission for the whole tree.
		mux.Handle("POST /api/v1/regions", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.CreateRegion))
		mux.Handle("POST /api/v1/locations", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.CreateLocation))
		mux.Handle("POST /api/v1/buildings", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.CreateBuilding))
		mux.Handle("POST /api/v1/rooms", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.CreateRoom))
		mux.Handle("PATCH /api/v1/regions/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.UpdateRegion))
		mux.Handle("PATCH /api/v1/locations/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.UpdateLocation))
		mux.Handle("PATCH /api/v1/buildings/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.UpdateBuilding))
		mux.Handle("PATCH /api/v1/rooms/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.UpdateRoom))
		mux.Handle("DELETE /api/v1/regions/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.DeleteRegion))
		mux.Handle("DELETE /api/v1/locations/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.DeleteLocation))
		mux.Handle("DELETE /api/v1/buildings/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.DeleteBuilding))
		mux.Handle("DELETE /api/v1/rooms/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.DeleteRoom))

		// Business Unit tier — the optional top-of-hierarchy layer.
		// List is open to any authenticated user (sidebar tree needs it);
		// mutations gate on business_unit.crud AND the tenant flag
		// (portalapi.CreateBusinessUnit rejects with 400 when the flag
		// is off).
		// Room tags (migration 0070): anyone with the dashboard can list
		// them, for the filters; changing them is part of the room structure.
		mux.Handle("GET /api/v1/room-tags", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListRoomTags))
		mux.Handle("POST /api/v1/room-tags", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.CreateRoomTag))
		mux.Handle("POST /api/v1/room-tags/import", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.ImportRoomTags))
		mux.Handle("PATCH /api/v1/room-tags/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.UpdateRoomTag))
		mux.Handle("DELETE /api/v1/room-tags/{id}", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.DeleteRoomTag))
		mux.Handle("POST /api/v1/room-tags/{id}/rooms", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.BulkRoomTag))
		mux.Handle("PUT /api/v1/rooms/{id}/tags", wrapPerm(portalauth.PermHierarchyCRUD, portal.Portal.SetRoomTags))
		mux.Handle("GET /api/v1/business-units", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListBusinessUnits))
		mux.Handle("POST /api/v1/business-units", wrapPerm(portalauth.PermBusinessUnitCRUD, portal.Portal.CreateBusinessUnit))
		mux.Handle("PATCH /api/v1/business-units/{id}", wrapPerm(portalauth.PermBusinessUnitCRUD, portal.Portal.UpdateBusinessUnit))
		mux.Handle("DELETE /api/v1/business-units/{id}", wrapPerm(portalauth.PermBusinessUnitCRUD, portal.Portal.DeleteBusinessUnit))

		// Command channel. Split single-device, reconnect, and bulk so a
		// role can be defined as e.g. "can reconnect but not send arbitrary
		// commands" — useful for a signage tech who's meant to power-cycle
		// but not change inputs.
		mux.Handle("POST /api/v1/devices/{id}/command", wrapPerm(portalauth.PermCommandDevice, portal.Portal.SubmitCommand))
		mux.Handle("POST /api/v1/devices/{id}/reconnect", wrapPerm(portalauth.PermReconnectDevice, portal.Portal.SubmitReconnect))
		mux.Handle("POST /api/v1/commands/bulk", wrapPerm(portalauth.PermCommandBulk, portal.Portal.SubmitBulkCommand))

		// Alert lifecycle — acknowledge and resolve are separately gated.
		mux.Handle("POST /api/v1/alerts/{id}/acknowledge", wrapPerm(portalauth.PermAlertAcknowledge, portal.Portal.AcknowledgeAlert))
		mux.Handle("POST /api/v1/alerts/{id}/resolve", wrapPerm(portalauth.PermAlertResolve, portal.Portal.ResolveAlert))

		// Firmware policy — single permission for the whole target CRUD.
		mux.Handle("POST /api/v1/firmware/targets", wrapPerm(portalauth.PermFirmwareTargetCRUD, portal.Portal.UpsertFirmwareTarget))
		mux.Handle("DELETE /api/v1/firmware/targets/{id}", wrapPerm(portalauth.PermFirmwareTargetCRUD, portal.Portal.DeleteFirmwareTarget))

		// Notification channel CRUD vs test-send. Split so an ops-team role
		// can verify their own on-call channels (test) without owning full
		// channel management (crud).
		mux.Handle("POST /api/v1/notifications/channels", wrapPerm(portalauth.PermNotificationCRUD, portal.Portal.CreateNotificationChannel))
		mux.Handle("PATCH /api/v1/notifications/channels/{id}", wrapPerm(portalauth.PermNotificationCRUD, portal.Portal.UpdateNotificationChannel))
		mux.Handle("DELETE /api/v1/notifications/channels/{id}", wrapPerm(portalauth.PermNotificationCRUD, portal.Portal.DeleteNotificationChannel))
		mux.Handle("POST /api/v1/notifications/channels/{id}/test", wrapPerm(portalauth.PermNotificationTest, portal.Portal.TestNotificationChannel))

		// Integrations (Poly Lens). Reads need only view.dashboard; connect,
		// test and disconnect need integration.manage; the Lens device
		// picker needs device.crud since it feeds adding devices.
		mux.Handle("GET /api/v1/integrations", wrapPerm(portalauth.PermViewDashboard, portal.Portal.ListIntegrations))
		mux.Handle("POST /api/v1/integrations/poly_lens/test", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.TestPolyLens))
		mux.Handle("PUT /api/v1/integrations/poly_lens", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.PutPolyLens))
		mux.Handle("DELETE /api/v1/integrations/poly_lens", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.DeletePolyLens))
		mux.Handle("GET /api/v1/integrations/poly_lens/devices", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.ListPolyLensDevices))
		// Neat Pulse: the same permissions as Poly Lens.
		mux.Handle("POST /api/v1/integrations/neat_pulse/test", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.TestNeatPulse))
		mux.Handle("PUT /api/v1/integrations/neat_pulse", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.PutNeatPulse))
		mux.Handle("DELETE /api/v1/integrations/neat_pulse", wrapPerm(portalauth.PermIntegrationManage, portal.Portal.DeleteNeatPulse))
		mux.Handle("GET /api/v1/integrations/neat_pulse/devices", wrapPerm(portalauth.PermDeviceCRUD, portal.Portal.ListNeatPulseDevices))

		// Public-API token management. Portal-side CRUD for the /pub/v1
		// integration API keys — list gates on api_token.view (so an
		// auditor can inspect the fleet without minting rights) and
		// mint/revoke gate on api_token.manage.
		mux.Handle("GET /api/v1/api-tokens", wrapPerm(portalauth.PermAPITokenView, portal.Portal.ListAPITokens))
		mux.Handle("POST /api/v1/api-tokens", wrapPerm(portalauth.PermAPITokenManage, portal.Portal.CreateAPIToken))
		mux.Handle("DELETE /api/v1/api-tokens/{id}", wrapPerm(portalauth.PermAPITokenManage, portal.Portal.RevokeAPIToken))
	}

	// Public / integration API (/pub/v1). Auth is a distinct api_tokens-
	// backed resolver — no portal session tokens, no X-Customer-Scope
	// header, no vendor bypass. Every route composes inside
	// pubAPI.Resolver.Middleware. Scope gates are separate from the
	// tenant RBAC — a token carries the scopes it was minted with, and
	// v1 restricts those to view.* keys at issuance time.
	//
	// Ping is unscoped (any valid token) so an integrator can smoke-
	// test auth without knowing which scopes their token holds.
	if pubAPI != nil && pubAPI.Resolver != nil && pubAPI.Handler != nil {
		// CORS on every /pub/v1 response so browser-based tooling
		// (Swagger UI, integrator dashboards, third-party SPAs)
		// can call the API from any origin. Authorization is a
		// bearer token in a request header, not a cookie, so
		// Access-Control-Allow-Origin: * is safe — the browser
		// doesn't send credentials automatically with `*`, but a
		// bearer token added by the caller isn't a "credential"
		// under the fetch spec, so it flows either way.
		cors := func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Access-Control-Allow-Origin", "*")
				w.Header().Set("Access-Control-Allow-Methods", "GET, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
				w.Header().Set("Access-Control-Max-Age", "600")
				if r.Method == http.MethodOptions {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				h.ServeHTTP(w, r)
			})
		}
		pubWrap := func(h http.HandlerFunc) http.Handler {
			return cors(pubAPI.Resolver.Middleware(h))
		}
		pubWrapScope := func(scope string, h http.HandlerFunc) http.Handler {
			return cors(pubAPI.Resolver.Middleware(pubapi.RequireScope(scope)(h)))
		}
		mux.Handle("GET /pub/v1/ping", pubWrap(pubAPI.Handler.Ping))

		// OpenAPI + Swagger UI are unauthenticated: an integrator
		// wants to browse the spec BEFORE minting their first token,
		// and Postman/Insomnia import a spec by URL without a bearer
		// header. Nothing is actually callable from Swagger UI's "Try
		// it out" without pasting a real token in the Authorize
		// dialog, so leaving these open changes no risk surface.
		mux.Handle("GET /pub/v1/openapi.json", cors(http.HandlerFunc(pubAPI.Handler.OpenAPISpec)))
		mux.Handle("GET /pub/v1/docs", cors(http.HandlerFunc(pubAPI.Handler.SwaggerUI)))

		// Every path also needs an OPTIONS handler so browser
		// preflight against Authorization: Bearer succeeds. Register
		// against the same paths — the cors wrapper short-circuits
		// on OPTIONS before the auth middleware runs, so the
		// preflight returns 204 without needing a token.
		optionsPreflight := cors(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// Not reached — cors() handles OPTIONS above. This body
			// only fires if a non-OPTIONS request hits this route,
			// which the mux prevents by method matching.
			w.WriteHeader(http.StatusMethodNotAllowed)
		}))
		for _, p := range []string{
			"/pub/v1/ping",
			"/pub/v1/openapi.json",
			"/pub/v1/docs",
			"/pub/v1/devices",
			"/pub/v1/devices/{id}",
			"/pub/v1/devices/{id}/telemetry",
			"/pub/v1/devices/{id}/events",
			"/pub/v1/buildings",
			"/pub/v1/rooms",
			"/pub/v1/assets",
			"/pub/v1/assets/{id}",
			"/pub/v1/alerts",
			"/pub/v1/events",
			"/pub/v1/audit",
			"/pub/v1/room-readiness/rooms",
			"/pub/v1/room-readiness/runs",
			"/pub/v1/room-readiness/runs/{id}",
			"/pub/v1/firmware",
		} {
			mux.Handle("OPTIONS "+p, optionsPreflight)
		}

		// Devices — list + detail + telemetry + per-device events.
		mux.Handle("GET /pub/v1/devices",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.ListDevices))
		mux.Handle("GET /pub/v1/devices/{id}",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.GetDevice))
		mux.Handle("GET /pub/v1/devices/{id}/telemetry",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.GetDeviceTelemetry))
		mux.Handle("GET /pub/v1/devices/{id}/events",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.GetDeviceEvents))

		// Firmware — the fleet's versions against the targets set on the
		// Firmware page. Its own scope, view.firmware.
		mux.Handle("GET /pub/v1/firmware",
			pubWrapScope(portalauth.PermViewFirmware, pubAPI.Handler.ListFirmware))

		// Hierarchy — flat lists, no pagination.
		mux.Handle("GET /pub/v1/buildings",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.ListBuildings))
		mux.Handle("GET /pub/v1/rooms",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.ListRooms))

		// Assets — CMDB list + detail. Distinct from devices: an asset row
		// can exist without a monitored device (mount, cable, spare
		// remote), so this is what integrators sync into their inventory
		// system. Gated on view.assets — separate from view.dashboard so
		// a customer can mint a read-CMDB-only token without exposing
		// device telemetry.
		mux.Handle("GET /pub/v1/assets",
			pubWrapScope(portalauth.PermViewAssets, pubAPI.Handler.ListAssets))
		mux.Handle("GET /pub/v1/assets/{id}",
			pubWrapScope(portalauth.PermViewAssets, pubAPI.Handler.GetAsset))

		// Cross-cutting reads.
		mux.Handle("GET /pub/v1/alerts",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.ListAlerts))
		mux.Handle("GET /pub/v1/events",
			pubWrapScope(portalauth.PermViewDashboard, pubAPI.Handler.ListEvents))

		// Audit trail — its own scope so a SIEM token can read changes
		// without device data, and a dashboard token can't read the trail.
		mux.Handle("GET /pub/v1/audit",
			pubWrapScope(portalauth.PermViewAudit, pubAPI.Handler.ListAudit))

		// Room Readiness — nightly run results, including each test
		// routine step. Its own scope (nightly.view), as in the portal.
		mux.Handle("GET /pub/v1/room-readiness/rooms",
			pubWrapScope(portalauth.PermNightlyView, pubAPI.Handler.ListReadinessRooms))
		mux.Handle("GET /pub/v1/room-readiness/runs",
			pubWrapScope(portalauth.PermNightlyView, pubAPI.Handler.ListReadinessRuns))
		mux.Handle("GET /pub/v1/room-readiness/runs/{id}",
			pubWrapScope(portalauth.PermNightlyView, pubAPI.Handler.GetReadinessRun))
	}

	// Bridge-side command channel — HMAC-authenticated, same scheme as /ingest.
	if bridgeCommands.Poll != nil {
		mux.Handle("POST /bridge/poll", bridgeCommands.Poll)
	}
	if bridgeCommands.Result != nil {
		mux.Handle("POST /bridge/commands/{id}/result", bridgeCommands.Result)
	}
	if bridgeCommands.UpdateStatus != nil {
		mux.Handle("POST /bridge/update-status", bridgeCommands.UpdateStatus)
	}

	// Bridge-side config channel — same HMAC scheme. POST not GET because every
	// bridge call signs the request body, and a GET with no body can't.
	if bridgeConfig.GetConfig != nil {
		mux.Handle("POST /bridge/config", bridgeConfig.GetConfig)
	}
	if bridgeConfig.PutConfig != nil {
		mux.Handle("PUT /bridge/config", bridgeConfig.PutConfig)
	}

	var handler http.Handler = securityHeaders(logging(log, mux))
	if remoteAccess != nil {
		if remoteAccess.Tunnel != nil {
			mux.Handle("GET /bridge/tunnel", remoteAccess.Tunnel)
		}
		if remoteAccess.Sessions != nil {
			// Session addresses go straight to the device proxy, unlogged:
			// a device page is dozens of requests, and the session itself
			// is in the audit log.
			logged := handler
			handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if remoteAccess.Sessions.IsAccessHost(r.Host) {
					remoteAccess.Sessions.ServeHTTP(w, r)
					return
				}
				logged.ServeHTTP(w, r)
			})
		}
	}

	return &http.Server{
		Addr:    addr,
		Handler: handler,
		// WriteTimeout must exceed portalCommandWait (30s) so a slow
		// command still returns 200 with a real result rather than
		// having the connection killed mid-write. 45s gives headroom
		// for the response marshal + network flush on top of the wait.
		ReadTimeout:  15 * time.Second,
		WriteTimeout: 45 * time.Second,
		IdleTimeout:  60 * time.Second,
	}
}

// securityHeaders sets the browser hardening headers on every API response.
// The portal proxies /api, /public and /pub through Next.js rewrites, which
// don't add the portal's own headers, so the cloud sets the same ones. Not
// applied to remote access sessions: those serve the device's own web UI.
func securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Strict-Transport-Security", "max-age=63072000; includeSubDomains")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Content-Security-Policy", "frame-ancestors 'none'; base-uri 'self'; object-src 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
		next.ServeHTTP(w, r)
	})
}

func logging(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		// Map tiles arrive dozens per pan; keep them out of the info log.
		level := slog.LevelInfo
		if strings.HasPrefix(r.URL.Path, "/api/v1/maps/tiles/") && rw.status < 500 {
			level = slog.LevelDebug
		}
		log.Log(r.Context(), level, "request",
			"method", r.Method,
			"path", logPath(r.URL.Path),
			"status", rw.status,
			"latency_ms", time.Since(start).Milliseconds(),
			"remote", r.RemoteAddr,
		)
	})
}

// logPath is r.URL.Path made safe for the request log. Roadmap share
// tokens (rmp_...) are bearer credentials carried in the path, so anything
// under /public/roadmap/ is logged as /public/roadmap/{token}, and any other
// path segment that looks like a share token is replaced too.
func logPath(p string) string {
	const roadmapPrefix = "/public/roadmap/"
	if strings.HasPrefix(p, roadmapPrefix) {
		return roadmapPrefix + "{token}"
	}
	if !strings.Contains(p, "rmp_") {
		return p
	}
	segs := strings.Split(p, "/")
	for i, s := range segs {
		if strings.HasPrefix(s, "rmp_") {
			segs[i] = "{token}"
		}
	}
	return strings.Join(segs, "/")
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

// Hijack passes through to the wrapped ResponseWriter so gorilla/websocket can
// upgrade /ws/events. Without this, Upgrade fails with "response does not
// implement http.Hijacker" and the route returns 500.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("statusWriter: underlying ResponseWriter does not implement http.Hijacker")
	}
	return hj.Hijack()
}

// Unwrap lets http.ResponseController reach the underlying writer, so a
// handler can lift the server's read/write timeouts for its own connection
// (the remote-access tunnel and device sessions do).
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush passes through so a streamed response (a device page proxied by
// remote access) reaches the browser as it's written.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}
