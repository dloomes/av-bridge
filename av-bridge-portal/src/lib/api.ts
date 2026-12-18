import type {
  AdapterInfo,
  AdapterLibrary,
  AlertItem,
  AlertsSummary,
  APITokenRow,
  AssetRow,
  AuditEntry,
  BuildingRow,
  BulkCommandResponse,
  Command,
  CollectorSummary,
  CommandRequest,
  CreateCollectorBody,
  CreateCollectorResponse,
  MoveConflict,
  MoveResult,
  CommandResponse,
  CreateAPITokenBody,
  CreateAPITokenResponse,
  CreateAssetBody,
  CreateCustomerBody,
  UpdateCustomerBody,
  CreateCustomerResponse,
  CreateDeviceBody,
  CreateLensDeviceBody,
  CreateRoleBody,
  CreateRoleMappingBody,
  CreateUserBody,
  DeviceDetail,
  DeviceEvent,
  DeviceSummary,
  DeviceUptimeRow,
  EnrollmentTokenResponse,
  FirmwareRow,
  FirmwareTarget,
  FirmwareTargetBody,
  FleetStatus,
  HealthResponse,
  NamedRow,
  NotificationChannel,
  NotificationChannelBody,
  PowerRow,
  RoleMappingRow,
  RoleRow,
  DeviceEventsRow,
  RoomUsageRow,
  WarrantyRow,
  Telemetry,
  UpdateAssetBody,
  UpdateCollectorBody,
  UpdateDeviceBody,
  UpdateRoleBody,
  UpdateRoleMappingBody,
  UpdateUserBody,
  UpdateVendorUserBody,
  UserRow,
  VendorUserRow,
  Roadmap,
  RoadmapItemBody,
  RoadmapLink,
  RoadmapNewLink,
  RoadmapPeriod,
  RoadmapSettings,
  SharedRoadmap,
  Integration,
  LensAccount,
  LensCredentials,
  LensDevicesResult,
  LensSaveBody,
  CreateNeatDeviceBody,
  NeatCredentials,
  NeatDevicesResult,
  NeatTestResult,
} from "./types";

// HTTP requests go to the Next.js dev server, which proxies to av-bridge via
// rewrites in next.config.mjs. This avoids CORS in the browser. To talk to a
// remote av-bridge, override the upstream when starting next: AV_BRIDGE_UPSTREAM=...
export const API_BASE = process.env.NEXT_PUBLIC_AV_BRIDGE_HTTP ?? "";

// WebSocket bypasses the browser's same-origin policy and connects directly,
// so when the bridge runs on another host point this at it explicitly.
export const WS_BASE =
  process.env.NEXT_PUBLIC_AV_BRIDGE_WS ?? "ws://localhost:8080";

// Bearer token comes from the active session set on sign-in. Falls back to
// the env-supplied key so smoke scripts and CI keep working when no browser
// session exists.
import { getScope, getToken, signOut } from "./session";
const FALLBACK_KEY = process.env.NEXT_PUBLIC_AV_BRIDGE_API_KEY ?? "";

export function currentToken(): string {
  return getToken() ?? FALLBACK_KEY;
}

// 401 on any authenticated call means the session is dead — expired,
// revoked, or the server was restarted. Clear the local session so AuthGuard
// bounces the user to /sign-in. Login itself is exempt because 401 there is
// a bad-password signal, not a session-death signal.
// A wall screen opened from a display link signs in with the link's token,
// held only in memory, so it never replaces (or signs out) anyone's own
// session in that browser. See app/display.
let displayToken: string | null = null;

export function setDisplayToken(token: string | null) {
  displayToken = token;
}

// handleUnauthorized lets callers outside request() (MapLibre tile loads)
// report a 401 the same way.
export function handleUnauthorized(path: string) {
  handle401IfSessionDeath(path);
}

function handle401IfSessionDeath(path: string) {
  if (displayToken) return; // the display page shows "link revoked" itself
  if (path.startsWith("/api/v1/auth/login")) return;
  if (typeof window === "undefined") return;
  signOut();
}

// Dashboards: a named, ordered list of widgets. Personal ones belong to the
// signed-in user; shared ones are published to the organisation by users
// with dashboard.share. See components/dashboard/widgets.tsx.
export type DashboardWidgetSize = "s" | "m" | "l" | "xl";

export interface DashboardWidget {
  id: string;
  type: string;
  size: DashboardWidgetSize;
  config?: Record<string, unknown>;
}

export interface DashboardSummary {
  id: string;
  name: string;
  shared: boolean;
  can_edit: boolean;
  widget_count: number;
  created_by: string;
  updated_at: string;
}

export interface Dashboard extends DashboardSummary {
  layout: { widgets: DashboardWidget[] };
}

export interface DisplayLink {
  id: string;
  name: string;
  dashboard_ids: string[];
  rotate_seconds: number;
  created_by: string;
  created_at: string;
  last_used_at: string | null;
}

export interface CurrentDisplay {
  name: string;
  dashboard_ids: string[];
  rotate_seconds: number;
}

export interface RoomInUse {
  room_id: string;
  room_name: string;
  building_name: string;
  in_call: boolean;
  people: number | null;
}

export interface RemoteSessionStart {
  id: string;
  url: string;
  scheme: "http" | "https";
  port: number;
  path: string;
  expires_at: string;
}

export interface RemoteSession {
  id: string;
  device_id: string;
  device_name: string;
  actor: string;
  kind: string;
  scheme: "http" | "https";
  port: number;
  created_at: string;
  launched_at: string | null;
  last_activity_at: string;
  expires_at: string;
  ended_at: string | null;
  end_reason: string | null;
  bytes_to_browser: number;
  bytes_to_device: number;
}

class ApiError extends Error {
  status: number;
  constructor(message: string, status: number) {
    super(message);
    this.status = status;
  }
}

export function authHeaders(): Record<string, string> {
  const headers: Record<string, string> = {};
  if (displayToken) {
    headers["Authorization"] = `Bearer ${displayToken}`;
    return headers;
  }
  const tok = currentToken();
  if (tok) headers["Authorization"] = `Bearer ${tok}`;
  // Vendor-acting-as-customer: only sent if a scope is set in session. The
  // cloud middleware rejects this from non-vendor users with 403.
  const scope = getScope();
  if (scope) headers["X-Customer-Scope"] = scope;
  return headers;
}

// Statuses that indicate a transient upstream failure (Amplify SSR
// nginx has returned before the backend saw the request, so retrying
// is safe even for POST/PATCH — no risk of duplicate side-effect).
// Any other 4xx/5xx is deterministic and shouldn't be retried.
const RETRYABLE_STATUS = new Set([502, 503, 504]);

// Small exponential backoff schedule between retries. Two retries =
// three total attempts, covering an Amplify SSR cold start (~1-3s)
// without making a genuinely-down backend feel any slower for the user.
const RETRY_DELAYS_MS = [200, 500];

async function sleep(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    const t = setTimeout(resolve, ms);
    if (signal) {
      const onAbort = () => {
        clearTimeout(t);
        reject(new DOMException("Aborted", "AbortError"));
      };
      if (signal.aborted) return onAbort();
      signal.addEventListener("abort", onAbort, { once: true });
    }
  });
}

// fetchWithRetry wraps fetch() with a small retry loop for the RETRYABLE_STATUS
// set. Retries the underlying fetch AND network-error throws (fetch itself
// rejects on TCP resets, which the Amplify SSR nginx sometimes triggers
// alongside its 502 body). AbortSignal is honoured — an aborted request
// stops retrying immediately.
async function fetchWithRetry(
  url: string,
  init: RequestInit & { signal?: AbortSignal }
): Promise<Response> {
  let lastErr: unknown;
  for (let attempt = 0; attempt <= RETRY_DELAYS_MS.length; attempt++) {
    try {
      const res = await fetch(url, init);
      if (!RETRYABLE_STATUS.has(res.status) || attempt === RETRY_DELAYS_MS.length) {
        return res;
      }
      // Drain the body so the connection can be reused.
      try {
        await res.text();
      } catch {}
    } catch (err) {
      lastErr = err;
      // Don't retry on abort — the caller wants to stop.
      if (err instanceof DOMException && err.name === "AbortError") throw err;
      if (attempt === RETRY_DELAYS_MS.length) throw err;
    }
    await sleep(RETRY_DELAYS_MS[attempt], init.signal);
  }
  // Unreachable — the loop above always returns or throws.
  throw lastErr ?? new Error("fetchWithRetry: exhausted attempts");
}

async function request<T>(
  path: string,
  init?: RequestInit & { signal?: AbortSignal }
): Promise<T> {
  const res = await fetchWithRetry(`${API_BASE}${path}`, {
    ...init,
    headers: {
      "Content-Type": "application/json",
      ...authHeaders(),
      ...(init?.headers ?? {}),
    },
    cache: "no-store",
  });
  if (!res.ok) {
    if (res.status === 401) handle401IfSessionDeath(path);
    let body = "";
    try {
      body = await res.text();
    } catch {}
    throw new ApiError(
      `${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
      res.status
    );
  }
  // 204 and any zero-length body — callers that use request<void> for
  // side-effect endpoints (PATCH /branding etc.) would otherwise trip
  // "Unexpected end of JSON input" from res.json(). Resolve with
  // undefined so the caller can ignore the return value.
  if (res.status === 204) {
    return undefined as T;
  }
  const text = await res.text();
  if (text.length === 0) {
    return undefined as T;
  }
  return JSON.parse(text) as T;
}

export interface EraseRequest {
  email: string;
  confirm: string;
  dry_run: boolean;
}

export interface EraseResult {
  stand_in: string;
  counts: Record<string, number>;
  actions: string[];
}

export interface PrivacyDownload {
  blob: Blob;
  filename: string;
}

// privacyDownload POSTs JSON and returns the ZIP body as a Blob, following
// the exportAssetsCSV fetch pattern.
async function privacyDownload(path: string, body: unknown): Promise<PrivacyDownload> {
  return blobDownload(path, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...authHeaders() },
    body: JSON.stringify(body),
  }, `access-request-${new Date().toISOString().slice(0, 10)}.zip`);
}

// blobDownload fetches a file with the bearer token and returns it as a Blob,
// taking the file name from Content-Disposition. A refused request throws an
// ApiError carrying the server's message, so the caller can show it.
async function blobDownload(
  path: string,
  init: RequestInit,
  fallbackName: string
): Promise<PrivacyDownload> {
  const res = await fetch(`${API_BASE}${path}`, {
    ...init,
    headers: { ...authHeaders(), ...(init.headers ?? {}) },
    cache: "no-store",
  });
  if (!res.ok) {
    if (res.status === 401) handle401IfSessionDeath(path);
    const text = await res.text().catch(() => "");
    throw new ApiError(
      `${res.status} ${res.statusText}${text ? `: ${text}` : ""}`,
      res.status
    );
  }
  const cd = res.headers.get("Content-Disposition") ?? "";
  const m = /filename="?([^";]+)"?/.exec(cd);
  const filename = m?.[1] ?? fallbackName;
  return { blob: await res.blob(), filename };
}

// MoveError carries the reported-ID clashes from a refused device move so
// the UI can name the devices.
export class MoveError extends Error {
  conflicts: MoveConflict[];
  constructor(message: string, conflicts: MoveConflict[]) {
    super(message);
    this.conflicts = conflicts;
  }
}

async function moveRequest(path: string, body: unknown): Promise<MoveResult> {
  const res = await fetch(`${API_BASE}${path}`, {
    method: "POST",
    headers: { "Content-Type": "application/json", ...authHeaders() },
    body: JSON.stringify(body),
    cache: "no-store",
  });
  const text = await res.text().catch(() => "");
  let parsed: { error?: string; conflicts?: MoveConflict[] } & Partial<MoveResult> = {};
  try {
    parsed = text ? JSON.parse(text) : {};
  } catch {}
  if (!res.ok) {
    if (res.status === 401) handle401IfSessionDeath(path);
    throw new MoveError(
      parsed.error ?? `${res.status} ${res.statusText}`,
      parsed.conflicts ?? []
    );
  }
  return { moved: parsed.moved ?? 0, unchanged: parsed.unchanged ?? 0 };
}

async function requestText(
  path: string,
  init?: RequestInit & { signal?: AbortSignal }
): Promise<string> {
  const res = await fetchWithRetry(`${API_BASE}${path}`, {
    ...init,
    headers: { ...authHeaders(), ...(init?.headers ?? {}) },
    cache: "no-store",
  });
  if (!res.ok) {
    throw new ApiError(`${res.status} ${res.statusText}`, res.status);
  }
  return res.text();
}

// DownloadItem mirrors the cloud's /public/downloads shape — one row
// per allowlisted binary. `available` is false in dev builds where
// the artefact wasn't baked into the image; the UI shows a disabled
// button in that case instead of a broken link.
export interface DownloadItem {
  key: string;
  filename: string;
  size_bytes: number;
  content_type: string;
  available: boolean;
}

export interface WhoamiResponse {
  user_id?: string;
  email?: string;
  name?: string;
  customer_id?: string;
  role: string;
  is_vendor?: boolean;
  roadmap_editor?: boolean;
  // Effective permission keys for the caller. For vendor accounts the
  // backend expands the "all permissions" bypass, so this list is always
  // authoritative for UI gating.
  permissions?: string[];
  building_scope_ids?: string[];
  // True when the caller is restricted at any hierarchy level. Only
  // whole-tenant users may change anyone's physical scope.
  is_scoped?: boolean;
  // Preferred landing page after sign-in. Defaults to "overview" on the
  // backend when a user has never chosen; both pages remain reachable
  // from the sidebar regardless.
  landing_page?: "overview" | "map";
}

export interface HelpdeskCustomer {
  id: string;
  name: string;
  entra_tenant_id?: string;
  // Set while the customer is offboarding; null otherwise.
  offboarding_started_at?: string | null;
  delete_after?: string | null;
}

export interface OffboardResult {
  customer_id: string;
  offboarding_started_at: string;
  delete_after: string;
}

// One offboarding in the Deletions list. status: "offboarding", "cancelled"
// or "deleted".
export interface DeletionItem {
  id: string;
  customer_id: string;
  customer_name: string;
  status: "offboarding" | "cancelled" | "deleted";
  started_at: string;
  started_by: string;
  cancelled_at: string | null;
  cancelled_by: string | null;
  deleted_at: string | null;
  delete_after: string | null;
  row_counts: Record<string, number> | null;
  downloads: { by?: string; at?: string }[];
}

export interface HelpdeskOverviewItem {
  id: string;
  name: string;
  entra_tenant_id?: string;
  slug?: string;
  devices_total: number;
  devices_online: number;
  devices_offline: number;
  devices_unknown: number;
  alerts_open: number;
  alerts_critical: number;
  collectors_total: number;
  last_bridge_seen?: string;
}

export interface LoginResponse {
  token: string;
  expires_at: string;
  role: string;
}

// Per-tenant branding, returned by GET /api/v1/branding. All fields are
// optional — an unbranded customer sends {} and the portal falls back to
// its default look. Image fields (logo, hero) are "data:image/...;base64,..."
// URIs so they can be used directly as <img src=>.
//
// Sign-in surface fields (sign_in_message, support_contact, sso_button_label,
// sign_in_hero_data_url) are surfaced pre-auth by /public/branding?slug=…
// so they render on the sign-in page before the user has credentials.
export interface Branding {
  display_name?: string;
  accent_color?: string;
  logo_data_url?: string;
  sign_in_message?: string;
  support_contact?: string;
  sso_button_label?: string;
  sign_in_hero_data_url?: string;
  // True only when the customer has an entra_tenant_id configured AND the
  // cloud is running with a customer Entra app registration. Gates whether
  // the sign-in page shows a live "Sign in with Microsoft" tile or the
  // inert "Coming soon" placeholder. Absent (older cloud) treats as false.
  sso_available?: boolean;
  // Per-customer flag (M4). When true AND sso_available is also true, the
  // sign-in page hides the email/password form entirely — Microsoft SSO
  // becomes the only route in. When sso_available is false the flag has
  // no visible effect (the guardrail on the PATCH endpoint prevents this
  // combination from being reachable via the admin UI).
  sso_required?: boolean;
  // Echoed on the authed GET only (not /public/branding) so the admin UI
  // can gate the SSO-only toggle behind "customer has an Entra tenant
  // set". Present on GET /api/v1/branding.
  entra_tenant_id?: string;
  // Vendor-toggled feature flag. When true the portal renders the
  // Business Unit tier (management on the hierarchy page, tree column,
  // scope picker in user admin). When false the tier is invisible even
  // if the tenant somehow has BU rows in the database.
  business_units_enabled?: boolean;
}

// Business Unit — optional top-of-hierarchy tier. Only usable when the
// tenant's Branding.business_units_enabled is true. See migration 0043
// on the backend for the schema.
// RoomTag — a customer's own label for rooms (Room tags page), any
// number per room. colour is a key of TAG_COLOURS (components/room-tags).
// tagParam is "&tag=<id>" for a room tag filter, or "" for none.
function tagParam(tag?: string): string {
  return tag ? `&tag=${encodeURIComponent(tag)}` : "";
}

export interface RoomTag {
  id: string;
  name: string;
  colour: string;
  description?: string;
  room_count: number;
  created_at: string;
  updated_at: string;
}

export interface RoomTagBody {
  name?: string;
  colour?: string;
  description?: string;
}

export interface RoomTagImportResult {
  processed: number;
  rooms_tagged: number;
  tags_created: string[];
  errors: { row: number; message: string }[];
}

export interface BusinessUnit {
  id: string;
  name: string;
  description?: string;
  created_at: string;
  updated_at: string;
}

export interface CreateBusinessUnitBody {
  name: string;
  description?: string;
}

export interface UpdateBusinessUnitBody {
  name?: string;
  description?: string;
}

export interface UpdateBrandingBody {
  display_name?: string;
  accent_color?: string;
  logo_data_url?: string;
  sign_in_message?: string;
  support_contact?: string;
  sso_button_label?: string;
  sign_in_hero_data_url?: string;
  // M4 SSO-only toggle. Setting true is guarded server-side to require
  // entra_tenant_id already be present; setting false is unconditional.
  sso_required?: boolean;
}

// Nightly Room Readiness schedule — the customer-level default row. See
// docs/nightly-lifecycle-spec.md for the full data model. Slice 1 exposes
// only this row; per-room overrides and routine CRUD land in later slices.
//
// GET /api/v1/nightly/schedule auto-provisions defaults on first read, so
// the portal never needs a "create schedule" flow.
export interface NightlySchedule {
  power_off_time: string;      // HH:MM (24h)
  power_on_time: string;       // HH:MM (24h)
  days_of_week: number[];      // ISO weekdays 1 (Mon) … 7 (Sun)
  timezone: string;            // IANA name
  helpdesk_email?: string;
  retention_days: number;      // floor of 30
  enabled: boolean;
  updated_at?: string;
}

// UpdateNightlyScheduleBody — pointer-per-field so an omitted field leaves
// the stored value alone, and an empty string clears the two nullable text
// fields (helpdesk_email, test_routine_id).
export interface UpdateNightlyScheduleBody {
  power_off_time?: string;
  power_on_time?: string;
  days_of_week?: number[];
  timezone?: string;
  helpdesk_email?: string;
  retention_days?: number;
  enabled?: boolean;
}

// One-off schedule date (GET /api/v1/nightly/dates). Closes a room, or
// every room when room_id is absent, for the day: no power-on, no
// readiness check. Or opens it with its own times (a weekend sitting, a
// late finish), whatever the weekly schedule says. A room's date wins
// over an every-room date.
export interface ScheduleDate {
  id: string;
  date: string;               // YYYY-MM-DD, the organisation's timezone
  room_id?: string;
  room_name?: string;
  tag_id?: string;            // a date for the rooms with this room tag
  tag_name?: string;
  closed: boolean;
  power_on_time?: string;     // HH:MM, open dates only; else the usual
  power_off_time?: string;    // HH:MM, open dates only; else the usual
  note?: string;
  created_by?: string;
}

export interface CreateScheduleDateBody {
  date: string;
  room_id?: string;
  tag_id?: string; // the rooms with this room tag; not with room_id
  closed: boolean;
  power_on_time?: string;
  power_off_time?: string;
  note?: string;
}

// Nightly-lifecycle per-room override row. Returned by
// GET /api/v1/nightly/rooms. Effective values are already resolved against
// the customer default; `has_override` badges rooms whose behaviour
// diverges from inherit.
// A room tag's power settings (GET /api/v1/nightly/tags), in the tags'
// priority order. configured: the tag has settings; unset fields inherit
// the default.
export interface PowerTagRow {
  tag_id: string;
  name: string;
  colour: string;
  priority?: number;
  room_count: number;
  configured: boolean;
  power_off_time?: string;
  power_on_time?: string;
  days_of_week?: number[];
}

export interface UpdatePowerTagBody {
  power_off_time?: string | null;
  power_on_time?: string | null;
  days_of_week?: number[] | null;
}

export interface NightlyRoomRow {
  room_id: string;
  room_name: string;
  building_id: string;
  building_name: string;
  location_name?: string;
  region_name?: string;
  effective_power_off_time: string;   // HH:MM
  effective_power_on_time: string;    // HH:MM
  effective_days_of_week: number[];   // ISO 1-7
  // The room tag the room's power settings come from, when one of its
  // tags has some; and what the room inherits (from that tag, else the
  // default) for the fields it doesn't set itself.
  tag_id?: string;
  tag_name?: string;
  inherited_power_off_time: string;
  inherited_power_on_time: string;
  inherited_days_of_week: number[];
  has_override: boolean;
  override_power_off_time?: string;   // present only when override sets it
  override_power_on_time?: string;
  override_days_of_week?: number[];
  excluded_until?: string;            // YYYY-MM-DD, if excluded through a date
  excluded_reason?: ExclusionReason;
  excluded_note?: string;
}

// ExclusionReason mirrors the CHECK constraint on
// room_nightly_config.excluded_reason (migration 0042). Any change here
// must be paired with a matching change to the backend allowlist.
export type ExclusionReason =
  | "in_use"
  | "active_incident"
  | "awaiting_replacement"
  | "planned_maintenance"
  | "other";

// Human-readable label for each reason, used everywhere we render an
// exclusion chip or dropdown option.
export const EXCLUSION_REASON_LABELS: Record<ExclusionReason, string> = {
  in_use: "In use",
  active_incident: "Active incident",
  awaiting_replacement: "Awaiting replacement",
  planned_maintenance: "Planned maintenance",
  other: "Other",
};

// UpdateRoomOverrideBody — three-state fields.
//   - undefined  → field omitted from request; server leaves stored value alone
//   - null       → explicit clear; server drops the override, room inherits
//                  the customer default for that field
//   - value      → set the override to this value
//
// TypeScript's `| null` on optional fields models this exactly.
export interface UpdateRoomOverrideBody {
  power_off_time?: string | null;
  power_on_time?: string | null;
  days_of_week?: number[] | null;
  excluded_until?: string | null;              // YYYY-MM-DD
  excluded_reason?: ExclusionReason | null;
  excluded_note?: string | null;
}

// DeferTonightBody — optional operator-supplied note explaining why the
// room is in use tonight. Absent body or empty string both treat the
// note as unset.
export interface DeferTonightBody {
  note?: string;
}

// DeferTonightResponse — what /defer-tonight returns after success.
export interface DeferTonightResponse {
  room_id: string;
  excluded_until: string;   // YYYY-MM-DD in tenant timezone
  excluded_reason: "in_use";
}

// Nightly test routine — reusable step sequence executed after power-on.
// Slice 2B handles storage only; step execution is Phase B territory.
export interface NightlyRoutineRow {
  id: string;
  name: string;
  description?: string;
  step_count: number;
  updated_at: string;
}

export interface NightlyRoutineDetail {
  id: string;
  name: string;
  description?: string;
  // Steps are an opaque JSON array here; a structured builder can layer
  // types on later. `unknown[]` (not `any[]`) so consumers must narrow.
  steps: unknown[];
  created_at: string;
  updated_at: string;
}

export interface CreateNightlyRoutineBody {
  name: string;
  description?: string;
  steps: unknown[];
}

export interface UpdateNightlyRoutineBody {
  name?: string;
  description?: string;
  steps?: unknown[];
}

// Nightly run — one row per scheduled cycle. Written by the scheduler
// (see internal/nightly.Scheduler); the portal is read-only here.
// power: the room switched off at night and back on. readiness: a test
// routine, on its own schedule (or Run now).
export type NightlyRunKind = "power" | "readiness";

export interface NightlyRunRow {
  id: string;
  kind: NightlyRunKind;
  room_id: string;
  room_name: string;
  building_id: string;
  building_name: string;
  location_name?: string;
  region_name?: string;
  routine_id?: string;
  routine_name?: string;
  phase: NightlyPhase;
  status: NightlyStatus;
  scheduled_at: string;
  started_at?: string;
  powered_on_at?: string;      // when the morning power-on began
  completed_at?: string;
  duration_seconds?: number;   // from power-on (or from the start, for Run now)
  failure_reason?: string;
}

// Every phase the state machine can be in. Kept in sync with the CHECK
// constraint in migration 0023 — a new phase there means adding here too.
export type NightlyPhase =
  | "pending"
  | "scheduled_off"
  | "off"
  | "scheduled_on"
  | "waking"
  | "warming"
  | "testing"
  | "ready"
  | "failed";

export type NightlyStatus =
  | "pending"
  | "in_progress"
  | "succeeded"
  | "failed"
  | "skipped";

// Step result inside a run. Phase B populates these; slice 3 dry-run
// leaves them empty (the runs list still works, detail page shows a
// "no step results yet" hint until the routine runner lands).
// Where one device's reading in a check step came from: a poll made for
// the step, or the device's last regular report.
export interface StepReading {
  device: string;
  source: "fresh" | "last_report" | "none";
  at?: string;
  age_s?: number;
}

// readingLabel says where a step's reading came from, in words.
export function readingLabel(r: StepReading): string {
  if (r.source === "fresh") return "Fresh poll";
  if (r.source === "none") return "No reading";
  if (r.age_s === undefined) return "Last report";
  const s = r.age_s;
  const age = s < 60 ? `${s} s` : s < 3600 ? `${Math.floor(s / 60)} m ${s % 60} s` : `${Math.floor(s / 3600)} h ${Math.floor((s % 3600) / 60)} m`;
  return `Last report, ${age} old`;
}

// A reading older than this is flagged: it may predate what the step
// was meant to catch (a power-on, a reboot).
export const STALE_READING_S = 120;

export interface NightlyStepRow {
  step_index: number;
  step_name: string;
  step_type: string;
  device_id?: string;
  device_name?: string;
  expected?: unknown;
  actual?: unknown;
  passed: boolean;
  error?: string;
  started_at?: string;
  completed_at?: string;
  readings?: StepReading[];   // check steps: where each device's reading came from
}

export interface NightlyRunDetail extends NightlyRunRow {
  steps: NightlyStepRow[];
}

export interface ListRunsOpts {
  from?: string;         // RFC 3339
  to?: string;           // RFC 3339
  room_id?: string;
  status?: string;       // csv of NightlyStatus values
  kind?: NightlyRunKind;
  limit?: number;
}

// Readiness checks — the routine half of Room Readiness, on its own
// schedule. GET/PATCH /api/v1/readiness/schedule.
export interface ReadinessSchedule {
  enabled: boolean;
  test_routine_id?: string;
  test_routine_name?: string;
  run_time: string;         // HH:MM
  days_of_week: number[];   // ISO 1-7
  timezone: string;         // shared, from the Settings tab
  updated_at?: string;
}

export interface UpdateReadinessScheduleBody {
  enabled?: boolean;
  test_routine_id?: string; // "" clears
  run_time?: string;
  days_of_week?: number[];
}

// One room's readiness check, resolved against the default, plus its
// power times (when the power schedule is on) for the clash warning.
export interface ReadinessRoomRow {
  room_id: string;
  room_name: string;
  building_id: string;
  building_name: string;
  location_name?: string;
  region_name?: string;
  effective_test_routine_id?: string;
  effective_test_routine_name?: string;
  effective_run_time: string;
  effective_days_of_week: number[];
  // The room tag the room's check comes from, when one of its tags has a
  // check; and what the room inherits (from that tag, else the default)
  // for the fields it doesn't set itself.
  tag_id?: string;
  tag_name?: string;
  inherited_test_routine_id?: string;
  inherited_test_routine_name?: string;
  inherited_run_time: string;
  inherited_days_of_week: number[];
  has_override: boolean;
  override_test_routine_id?: string;
  override_run_time?: string;
  override_days_of_week?: number[];
  excluded_until?: string;
  power_enabled: boolean;
  power_off_time?: string;
  power_on_time?: string;
}

// A room tag's readiness check (GET /api/v1/readiness/tags), in priority
// order. configured: the tag has a check; its unset fields inherit the
// default.
export interface ReadinessTagRow {
  tag_id: string;
  name: string;
  colour: string;
  priority?: number;
  room_count: number;
  configured: boolean;
  test_routine_id?: string;
  test_routine_name?: string;
  run_time?: string;
  days_of_week?: number[];
}

// Three-state like UpdateRoomOverrideBody: undefined = leave, null =
// inherit the default, value = the room's own.
export interface UpdateReadinessRoomBody {
  test_routine_id?: string | null;
  run_time?: string | null;
  days_of_week?: number[] | null;
}

// pollCommandUntilTerminal polls GET /api/v1/commands/{id} until the row
// reaches a terminal state (succeeded / failed / cancelled) or the caller's
// signal aborts or we hit the client-side ceiling. Ceiling is deliberately
// generous — some vendor commands (reboot, cold-session recovery) legitimately
// take 30-60 seconds and the operator would rather see a slow spinner than a
// spurious error. On success returns the stored CommandResponse from the
// row's `result` field. On failure throws with the device's error message
// so upstream toast rendering just works.
const COMMAND_POLL_INTERVAL_MS = 750;
const COMMAND_POLL_CEILING_MS = 90_000;

// Readable text for the cloud's own command failure codes (as opposed to
// errors reported by the device, which pass through as-is).
const COMMAND_ERROR_TEXT: Record<string, string> = {
  expired:
    "The collector didn't pick this command up within 10 minutes, so it was cancelled. Check the collector is online.",
  bridge_timeout:
    "The collector accepted this command but never reported a result.",
};

async function pollCommandUntilTerminal(
  commandId: string,
  signal?: AbortSignal
): Promise<CommandResponse> {
  const started = Date.now();
  const url = `${API_BASE}/api/v1/commands/${encodeURIComponent(commandId)}`;
  while (Date.now() - started < COMMAND_POLL_CEILING_MS) {
    if (signal?.aborted) {
      throw new DOMException("Aborted", "AbortError");
    }
    const res = await fetchWithRetry(url, {
      headers: authHeaders(),
      cache: "no-store",
      signal,
    });
    if (!res.ok) {
      if (res.status === 401) handle401IfSessionDeath(url);
      const body = await res.text().catch(() => "");
      throw new ApiError(
        `poll command ${commandId}: ${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
        res.status
      );
    }
    const cmd = (await res.json()) as Command;
    if (cmd.status === "succeeded") {
      return (
        cmd.result ?? { raw: "", latency_ms: 0 }
      );
    }
    if (cmd.status === "failed" || cmd.status === "cancelled") {
      throw new ApiError(
        (cmd.error && COMMAND_ERROR_TEXT[cmd.error]) || cmd.error || `command ${cmd.status}`,
        cmd.status === "cancelled" ? 499 : 500
      );
    }
    await sleep(COMMAND_POLL_INTERVAL_MS, signal);
  }
  throw new ApiError(
    `command ${commandId} still ${"pending"} after ${COMMAND_POLL_CEILING_MS / 1000}s`,
    504
  );
}

export interface CollectorLogLine {
  id: number;
  ts: string;
  level: "DEBUG" | "INFO" | "WARN" | "ERROR";
  msg: string;
  attrs?: Record<string, unknown>;
}

export interface CollectorLogPage {
  collector: { id: string; name: string };
  logs: CollectorLogLine[];
  next_before: number | null;
}

export interface CollectorLogFilter {
  level?: "info" | "warn" | "error";
  q?: string;
  before?: number;
  limit?: number;
}

function collectorLogQuery(f: CollectorLogFilter): string {
  const p = new URLSearchParams();
  if (f.level) p.set("level", f.level);
  if (f.q?.trim()) p.set("q", f.q.trim());
  if (f.before) p.set("before", String(f.before));
  if (f.limit) p.set("limit", String(f.limit));
  return p.toString();
}

const ROADMAP_ED = "/api/v1/helpdesk/roadmap";

// Self-hosted maps (cloud internal/maps). tiles.json describes the UK
// vector tile archive; its tile URL is relative to the API origin and
// carries the archive version so tiles cache as immutable.
export interface MapTileJSON {
  version: string;
  tiles: string[];
  minzoom: number;
  maxzoom: number;
  bounds: [number, number, number, number];
  attribution: string;
}

export interface PostcodeHit {
  postcode: string;
  lat: number;
  lon: number;
}

// Outcome of a postcode lookup. code mirrors the cloud's error codes:
// invalid_postcode, not_found, northern_ireland, unavailable.
export type PostcodeLookup =
  | ({ ok: true } & PostcodeHit)
  | { ok: false; code: string; message: string };

// lookupPostcode asks the cloud for a GB postcode's coordinates (OS
// Code-Point Open, served from our own storage).
export async function lookupPostcode(q: string): Promise<PostcodeLookup> {
  let res: Response;
  try {
    res = await fetchWithRetry(
      `${API_BASE}/api/v1/maps/postcode?q=${encodeURIComponent(q)}`,
      { headers: authHeaders(), cache: "no-store" }
    );
  } catch {
    return { ok: false, code: "unavailable", message: "Postcode lookup failed - check your connection." };
  }
  if (res.ok) {
    const hit = (await res.json()) as PostcodeHit;
    return { ok: true, ...hit };
  }
  if (res.status === 401) handle401IfSessionDeath("/api/v1/maps/postcode");
  let body: { error?: string; message?: string } = {};
  try {
    body = await res.json();
  } catch {}
  return {
    ok: false,
    code: body.error ?? (res.status === 404 ? "not_found" : "unavailable"),
    message: body.message ?? `Postcode lookup failed (${res.status}).`,
  };
}

export const api = {
  // -- maps --------------------------------------------------------------------
  // Throws (404) when the server has no map tiles configured.
  getMapTiles: (signal?: AbortSignal) =>
    request<MapTileJSON>("/api/v1/maps/tiles.json", { signal }),

  // -- roadmap -----------------------------------------------------------------
  getRoadmap: (signal?: AbortSignal) =>
    request<Roadmap>("/api/v1/roadmap", { signal }),

  // Editor writes (Involve users flagged roadmap_editor). Each returns the
  // whole roadmap, except the link calls.
  saveRoadmapSettings: (
    b: Pick<RoadmapSettings, "title" | "headline" | "lede" | "disclaimer" | "as_of">
  ) => request<Roadmap>(ROADMAP_ED + "/settings", { method: "PUT", body: JSON.stringify(b) }),
  createRoadmapItem: (b: RoadmapItemBody) =>
    request<Roadmap>(ROADMAP_ED + "/items", { method: "POST", body: JSON.stringify(b) }),
  updateRoadmapItem: (id: string, b: RoadmapItemBody) =>
    request<Roadmap>(`${ROADMAP_ED}/items/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(b),
    }),
  deleteRoadmapItem: (id: string) =>
    request<Roadmap>(`${ROADMAP_ED}/items/${encodeURIComponent(id)}`, { method: "DELETE" }),
  orderRoadmapItems: (b: { theme_id: string; period: number; ids: string[] }) =>
    request<Roadmap>(ROADMAP_ED + "/items/order", { method: "PUT", body: JSON.stringify(b) }),
  saveRoadmapPeriods: (b: Pick<RoadmapPeriod, "name" | "months" | "is_current">[]) =>
    request<Roadmap>(ROADMAP_ED + "/periods", { method: "PUT", body: JSON.stringify(b) }),
  saveRoadmapThemes: (b: { id: string; name: string; note: string }[]) =>
    request<Roadmap>(ROADMAP_ED + "/themes", { method: "PUT", body: JSON.stringify(b) }),
  saveRoadmapShipped: (b: { id: string; when: string; title: string }[]) =>
    request<Roadmap>(ROADMAP_ED + "/shipped", { method: "PUT", body: JSON.stringify(b) }),
  listRoadmapLinks: (signal?: AbortSignal) =>
    request<{ links: RoadmapLink[] }>(ROADMAP_ED + "/links", { signal }),
  createRoadmapLink: (b: { name: string; expires_in_days: number }) =>
    request<RoadmapNewLink>(ROADMAP_ED + "/links", { method: "POST", body: JSON.stringify(b) }),
  revokeRoadmapLink: (id: string) =>
    request<{ links: RoadmapLink[] }>(`${ROADMAP_ED}/links/${encodeURIComponent(id)}/revoke`, {
      method: "POST",
    }),
  deleteRoadmapLink: (id: string) =>
    request<{ links: RoadmapLink[] }>(`${ROADMAP_ED}/links/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  // Public share link. Plain fetch on purpose: no session header goes to a
  // page a customer opens from an emailed link.
  getSharedRoadmap: async (token: string, signal?: AbortSignal): Promise<SharedRoadmap> => {
    const res = await fetch(`${API_BASE}/public/roadmap/${encodeURIComponent(token)}`, {
      signal,
      cache: "no-store",
      credentials: "omit",
      referrerPolicy: "no-referrer",
    });
    if (!res.ok) {
      let msg = "";
      try {
        msg = ((await res.json()) as { error?: string }).error ?? "";
      } catch {}
      throw new ApiError(msg || `${res.status} ${res.statusText}`, res.status);
    }
    return (await res.json()) as SharedRoadmap;
  },

  // -- auth --------------------------------------------------------------------
  //
  // Login is intentionally NOT guarded by AuthGuard — the caller has no token
  // yet. The returned token goes into localStorage via signIn() before the
  // portal reads /whoami to hydrate the rest of the session.
  login: (email: string, password: string, signal?: AbortSignal) =>
    request<LoginResponse>("/api/v1/auth/login", {
      method: "POST",
      body: JSON.stringify({ email, password }),
      signal,
    }),

  logout: async (signal?: AbortSignal): Promise<void> => {
    // Best-effort — tell the server to revoke the session so a leaked token
    // can't outlive the sign-out click. A network failure here still clears
    // local session state; the caller does that after this resolves.
    try {
      await fetch(`${API_BASE}/api/v1/auth/logout`, {
        method: "POST",
        headers: authHeaders(),
        signal,
        cache: "no-store",
      });
    } catch {
      // ignore — we still want to clear the local token
    }
  },

  changePassword: (
    current_password: string,
    new_password: string,
    signal?: AbortSignal
  ): Promise<void> =>
    fetch(`${API_BASE}/api/v1/auth/change-password`, {
      method: "POST",
      headers: { "Content-Type": "application/json", ...authHeaders() },
      body: JSON.stringify({ current_password, new_password }),
      signal,
      cache: "no-store",
    }).then(async (res) => {
      if (!res.ok) {
        let body = "";
        try { body = await res.text(); } catch {}
        throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
      }
    }),

  // Public — pre-login. Always resolves; the server returns 202 regardless
  // of whether the email matches a user so we can't accidentally surface
  // enumeration info to the caller. Only throws on transport errors.
  requestPasswordReset: async (
    email: string,
    signal?: AbortSignal
  ): Promise<void> => {
    await fetch(`${API_BASE}/public/password-reset/request`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ email }),
      signal,
      cache: "no-store",
    });
  },

  // Public — completes a reset started via the email link. Bubbles the
  // server's error body up so the form can render "link expired or already
  // used" vs "password shorter than 12 characters" copy without probing.
  completePasswordReset: async (
    token: string,
    new_password: string,
    signal?: AbortSignal
  ): Promise<void> => {
    const res = await fetch(`${API_BASE}/public/password-reset/complete`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ token, new_password }),
      signal,
      cache: "no-store",
    });
    if (!res.ok) {
      let body = "";
      try {
        body = await res.text();
      } catch {}
      let msg = `${res.status} ${res.statusText}`;
      if (body) {
        try {
          const parsed = JSON.parse(body) as { error?: string };
          if (parsed.error) msg = parsed.error;
        } catch {
          msg = body;
        }
      }
      throw new ApiError(msg, res.status);
    }
  },

  whoami: (signal?: AbortSignal) =>
    request<WhoamiResponse>("/api/v1/whoami", { signal }),

  updatePreferences: (
    body: { landing_page?: "overview" | "map" },
    signal?: AbortSignal
  ) =>
    request<{ landing_page: string }>("/api/v1/me/preferences", {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  // Downloads are served from the cloud's public surface — no auth
  // needed because the artefacts are public (customer sites fetch
  // them during collector enrolment). Signing lands as a follow-up.
  listDownloads: (signal?: AbortSignal) =>
    request<DownloadItem[]>("/public/downloads", { signal }),

  getBranding: (signal?: AbortSignal) =>
    request<Branding>("/api/v1/branding", { signal }),

  updateBranding: (body: UpdateBrandingBody) =>
    request<void>("/api/v1/branding", { method: "PATCH", body: JSON.stringify(body) }),

  getNightlySchedule: (signal?: AbortSignal) =>
    request<NightlySchedule>("/api/v1/nightly/schedule", { signal }),

  updateNightlySchedule: (body: UpdateNightlyScheduleBody) =>
    request<void>("/api/v1/nightly/schedule", {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  listNightlyRooms: (signal?: AbortSignal) =>
    request<NightlyRoomRow[]>("/api/v1/nightly/rooms", { signal }),

  updateRoomOverride: (roomID: string, body: UpdateRoomOverrideBody) =>
    request<void>(`/api/v1/nightly/rooms/${encodeURIComponent(roomID)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  deleteRoomOverride: (roomID: string) =>
    request<void>(`/api/v1/nightly/rooms/${encodeURIComponent(roomID)}`, {
      method: "DELETE",
    }),

  listPowerTags: (signal?: AbortSignal) =>
    request<PowerTagRow[]>("/api/v1/nightly/tags", { signal }),

  updatePowerTag: (tagID: string, body: UpdatePowerTagBody) =>
    request<void>(`/api/v1/nightly/tags/${encodeURIComponent(tagID)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  resetPowerTag: (tagID: string) =>
    request<void>(`/api/v1/nightly/tags/${encodeURIComponent(tagID)}`, {
      method: "DELETE",
    }),

  listScheduleDates: (signal?: AbortSignal) =>
    request<ScheduleDate[]>("/api/v1/nightly/dates", { signal }),

  createScheduleDate: (body: CreateScheduleDateBody) =>
    request<{ id: string }>("/api/v1/nightly/dates", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  deleteScheduleDate: (id: string) =>
    request<void>(`/api/v1/nightly/dates/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  // Quick "room in use tonight" override — sets excluded_until to today
  // in the tenant timezone with reason "in_use". Gated on nightly.defer
  // (operators + admins), not nightly.manage.
  deferRoomTonight: (roomID: string, body?: DeferTonightBody) =>
    request<DeferTonightResponse>(
      `/api/v1/nightly/rooms/${encodeURIComponent(roomID)}/defer-tonight`,
      {
        method: "POST",
        body: JSON.stringify(body ?? {}),
      }
    ),

  listNightlyRoutines: (signal?: AbortSignal) =>
    request<NightlyRoutineRow[]>("/api/v1/nightly/routines", { signal }),

  getNightlyRoutine: (id: string, signal?: AbortSignal) =>
    request<NightlyRoutineDetail>(
      `/api/v1/nightly/routines/${encodeURIComponent(id)}`,
      { signal }
    ),

  createNightlyRoutine: (body: CreateNightlyRoutineBody) =>
    request<{ id: string }>("/api/v1/nightly/routines", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  updateNightlyRoutine: (id: string, body: UpdateNightlyRoutineBody) =>
    request<void>(`/api/v1/nightly/routines/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  deleteNightlyRoutine: (id: string) =>
    request<void>(`/api/v1/nightly/routines/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  getReadinessSchedule: (signal?: AbortSignal) =>
    request<ReadinessSchedule>("/api/v1/readiness/schedule", { signal }),

  updateReadinessSchedule: (body: UpdateReadinessScheduleBody) =>
    request<void>("/api/v1/readiness/schedule", {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  listReadinessRooms: (signal?: AbortSignal) =>
    request<ReadinessRoomRow[]>("/api/v1/readiness/rooms", { signal }),

  updateReadinessRoom: (roomID: string, body: UpdateReadinessRoomBody) =>
    request<void>(`/api/v1/readiness/rooms/${encodeURIComponent(roomID)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  resetReadinessRoom: (roomID: string) =>
    request<void>(`/api/v1/readiness/rooms/${encodeURIComponent(roomID)}`, {
      method: "DELETE",
    }),

  listReadinessTags: (signal?: AbortSignal) =>
    request<ReadinessTagRow[]>("/api/v1/readiness/tags", { signal }),

  // Same three-state body as a room's.
  updateReadinessTag: (tagID: string, body: UpdateReadinessRoomBody) =>
    request<void>(`/api/v1/readiness/tags/${encodeURIComponent(tagID)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  resetReadinessTag: (tagID: string) =>
    request<void>(`/api/v1/readiness/tags/${encodeURIComponent(tagID)}`, {
      method: "DELETE",
    }),

  // The tags in priority order: the first with a check wins for a room.
  setReadinessTagOrder: (tagIDs: string[]) =>
    request<void>("/api/v1/readiness/tag-order", {
      method: "PUT",
      body: JSON.stringify({ tag_ids: tagIDs }),
    }),

  listNightlyRuns: (opts?: ListRunsOpts, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (opts?.from) params.set("from", opts.from);
    if (opts?.to) params.set("to", opts.to);
    if (opts?.room_id) params.set("room_id", opts.room_id);
    if (opts?.status) params.set("status", opts.status);
    if (opts?.kind) params.set("kind", opts.kind);
    if (opts?.limit) params.set("limit", String(opts.limit));
    const q = params.toString();
    return request<NightlyRunRow[]>(
      "/api/v1/nightly/runs" + (q ? `?${q}` : ""),
      { signal }
    );
  },

  // Run history as CSV, one row per step result, with the same filters
  // as listNightlyRuns (no limit). Returns the raw text for download.
  exportNightlyRunsCSV: async (
    opts?: Omit<ListRunsOpts, "limit">
  ): Promise<string> => {
    const params = new URLSearchParams();
    if (opts?.from) params.set("from", opts.from);
    if (opts?.to) params.set("to", opts.to);
    if (opts?.room_id) params.set("room_id", opts.room_id);
    if (opts?.status) params.set("status", opts.status);
    if (opts?.kind) params.set("kind", opts.kind);
    const q = params.toString();
    const path = "/api/v1/nightly/runs/export.csv" + (q ? `?${q}` : "");
    const res = await fetch(`${API_BASE}${path}`, {
      headers: authHeaders(),
      cache: "no-store",
    });
    if (!res.ok) {
      if (res.status === 401) handle401IfSessionDeath(path);
      const body = await res.text().catch(() => "");
      throw new ApiError(
        `${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
        res.status
      );
    }
    return res.text();
  },

  getNightlyRun: (id: string, signal?: AbortSignal) =>
    request<NightlyRunDetail>(
      `/api/v1/nightly/runs/${encodeURIComponent(id)}`,
      { signal }
    ),

  sendNightlyDigestNow: () =>
    request<{ status: string }>("/api/v1/nightly/digest/send-now", {
      method: "POST",
    }),

  runRoutineNow: (roomID: string, routineID?: string) =>
    request<{ run_id: string; routine_id: string }>(
      `/api/v1/nightly/rooms/${encodeURIComponent(roomID)}/run-now`,
      {
        method: "POST",
        body: routineID ? JSON.stringify({ routine_id: routineID }) : undefined,
      },
    ),

  helpdeskCustomers: (signal?: AbortSignal) =>
    request<HelpdeskCustomer[]>("/api/v1/helpdesk/customers", { signal }),

  helpdeskOverview: (signal?: AbortSignal) =>
    request<HelpdeskOverviewItem[]>("/api/v1/helpdesk/overview", { signal }),

  health: (signal?: AbortSignal) =>
    request<HealthResponse>("/healthz", { signal }),

  fleetStatus: (signal?: AbortSignal) =>
    request<FleetStatus>("/api/v1/status", { signal }),

  listDevices: (
    signal?: AbortSignal,
    filters?: { collectorID?: string }
  ) => {
    const qs = new URLSearchParams();
    if (filters?.collectorID) qs.set("collector_id", filters.collectorID);
    const q = qs.toString();
    return request<DeviceSummary[]>(
      "/api/v1/devices" + (q ? `?${q}` : ""),
      { signal }
    );
  },

  getDevice: (id: string, signal?: AbortSignal) =>
    request<DeviceDetail>(`/api/v1/devices/${encodeURIComponent(id)}`, {
      signal,
    }),

  getTelemetry: (id: string, signal?: AbortSignal) =>
    request<Telemetry>(
      `/api/v1/devices/${encodeURIComponent(id)}/telemetry`,
      { signal }
    ),

  getDeviceEvents: (id: string, limit = 50, signal?: AbortSignal) =>
    request<DeviceEvent[]>(
      `/api/v1/devices/${encodeURIComponent(id)}/events?limit=${limit}`,
      { signal }
    ),

  // sendCommand posts a device command. Most commands complete synchronously
  // and the cloud returns 200 with a CommandResponse. Slow commands (cold Poly
  // session, chatty vendor protocol) can exceed the cloud's synchronous wait
  // ceiling (portalCommandWait, currently 30s), in which case the cloud returns
  // 202 with a {command_id} and expects the caller to poll GET /commands/{id}.
  // This handles both transparently so callers get a CommandResponse either
  // way — the promise just takes longer for a 202 path.
  sendCommand: async (
    id: string,
    body: CommandRequest,
    signal?: AbortSignal
  ): Promise<CommandResponse> => {
    const res = await fetchWithRetry(
      `${API_BASE}/api/v1/devices/${encodeURIComponent(id)}/command`,
      {
        method: "POST",
        body: JSON.stringify(body),
        headers: { "Content-Type": "application/json", ...authHeaders() },
        cache: "no-store",
        signal,
      }
    );
    if (res.status === 200) {
      return (await res.json()) as CommandResponse;
    }
    if (res.status === 202) {
      const queued = (await res.json()) as { command_id: string };
      return pollCommandUntilTerminal(queued.command_id, signal);
    }
    if (res.status === 401) handle401IfSessionDeath("/api/v1/devices/command");
    const errText = await res.text().catch(() => "");
    throw new ApiError(
      `${res.status} ${res.statusText}${errText ? `: ${errText}` : ""}`,
      res.status
    );
  },

  getCommand: (id: string, signal?: AbortSignal) =>
    request<Command>(`/api/v1/commands/${encodeURIComponent(id)}`, { signal }),

  sendBulkCommand: (
    body: { device_ids: string[]; name: string; args?: Record<string, unknown> },
    signal?: AbortSignal
  ) =>
    request<BulkCommandResponse>("/api/v1/commands/bulk", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  firmware: (signal?: AbortSignal) =>
    request<FirmwareRow[]>("/api/v1/firmware", { signal }),

  listFirmwareTargets: (signal?: AbortSignal) =>
    request<FirmwareTarget[]>("/api/v1/firmware/targets", { signal }),

  upsertFirmwareTarget: (body: FirmwareTargetBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/firmware/targets", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  deleteFirmwareTarget: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/firmware/targets/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  reconnectDevice: (id: string, signal?: AbortSignal) =>
    request<{ status: string; device_id: string }>(
      `/api/v1/devices/${encodeURIComponent(id)}/reconnect`,
      { method: "POST", signal }
    ),

  listDashboards: (signal?: AbortSignal) =>
    request<{ dashboards: DashboardSummary[]; can_share: boolean }>("/api/v1/dashboards", { signal }),

  getDashboard: (id: string, signal?: AbortSignal) =>
    request<Dashboard>(`/api/v1/dashboards/${encodeURIComponent(id)}`, { signal }),

  createDashboard: (body: { name: string; shared?: boolean; layout?: Dashboard["layout"] }) =>
    request<Dashboard>("/api/v1/dashboards", { method: "POST", body: JSON.stringify(body) }),

  updateDashboard: (id: string, body: { name?: string; shared?: boolean; layout?: Dashboard["layout"] }) =>
    request<Dashboard>(`/api/v1/dashboards/${encodeURIComponent(id)}`, {
      method: "PUT",
      body: JSON.stringify(body),
    }),

  deleteDashboard: (id: string) =>
    request<void>(`/api/v1/dashboards/${encodeURIComponent(id)}`, { method: "DELETE" }),

  listDisplayLinks: (signal?: AbortSignal) =>
    request<{ links: DisplayLink[] }>("/api/v1/display-links", { signal }),

  createDisplayLink: (body: { name: string; dashboard_ids: string[]; rotate_seconds: number }) =>
    request<{ link: DisplayLink; token: string }>("/api/v1/display-links", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  revokeDisplayLink: (id: string) =>
    request<void>(`/api/v1/display-links/${encodeURIComponent(id)}`, { method: "DELETE" }),

  // For a display link: its dashboards, in order, and how long to show each.
  currentDisplay: (signal?: AbortSignal) => request<CurrentDisplay>("/api/v1/display", { signal }),

  roomsInUse: (signal?: AbortSignal) => request<RoomInUse[]>("/api/v1/rooms/in-use", { signal }),

  // Remote access: starts a session on the device's web interface, relayed
  // through its Collector. The url opens once, within 5 minutes.
  startRemoteSession: (id: string, target?: { scheme?: "http" | "https"; port?: number; path?: string }) =>
    request<RemoteSessionStart>(
      `/api/v1/devices/${encodeURIComponent(id)}/remote-sessions`,
      { method: "POST", body: JSON.stringify(target ?? {}) }
    ),

  listRemoteSessions: (opts: { deviceId?: string; active?: boolean } = {}, signal?: AbortSignal) => {
    const q = new URLSearchParams();
    if (opts.deviceId) q.set("device_id", opts.deviceId);
    if (opts.active === false) q.set("active", "false");
    return request<{ sessions: RemoteSession[] }>(`/api/v1/remote-sessions?${q}`, { signal });
  },

  endRemoteSession: (id: string) =>
    request<void>(`/api/v1/remote-sessions/${encodeURIComponent(id)}`, { method: "DELETE" }),

  // -- device CRUD (admin-only on the cloud side; the dev portal token is
  // -- admin-roled by default, so all three work locally) -----------------------

  listCollectors: (signal?: AbortSignal) =>
    request<CollectorSummary[]>("/api/v1/collectors", { signal }),

  // A Collector's own log, newest first, a page at a time (pass the
  // previous page's next_before as `before`).
  collectorLogs: (id: string, f: CollectorLogFilter, signal?: AbortSignal) =>
    request<CollectorLogPage>(
      `/api/v1/collectors/${encodeURIComponent(id)}/logs?${collectorLogQuery(f)}`,
      { signal }
    ),

  // The matching lines as a text file, oldest first (up to 50,000).
  collectorLogsText: (id: string, f: CollectorLogFilter, signal?: AbortSignal) =>
    requestText(
      `/api/v1/collectors/${encodeURIComponent(id)}/logs?${collectorLogQuery({ ...f, before: undefined })}&format=text`,
      { signal }
    ),

  // Pre-provision a collector + mint an enrollment token in one call.
  // Response includes the raw token — display once, don't re-fetch.
  createCollector: (body: CreateCollectorBody, signal?: AbortSignal) =>
    request<CreateCollectorResponse>("/api/v1/collectors", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  // Fresh enrollment token for an already-created collector. Used when
  // the original token was lost or expired between create and site
  // visit, or to enrol replacement hardware. The collector's id doesn't
  // change; redeeming the token mints a new HMAC secret, which cuts off
  // whichever machine was enrolled before.
  reissueCollectorEnrollmentToken: (id: string, signal?: AbortSignal) =>
    request<EnrollmentTokenResponse>(
      `/api/v1/collectors/${encodeURIComponent(id)}/enrollment-token`,
      { method: "POST", signal }
    ),

  // Edit collector fields — name and update_window. Absent field means
  // "no change". Returns 204.
  updateCollector: async (
    id: string,
    body: UpdateCollectorBody,
    signal?: AbortSignal
  ): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/collectors/${encodeURIComponent(id)}`,
      {
        method: "PATCH",
        headers: { "Content-Type": "application/json", ...authHeaders() },
        body: JSON.stringify(body),
        signal,
        cache: "no-store",
      }
    );
    if (!res.ok) {
      let text = "";
      try { text = await res.text(); } catch {}
      let msg = `${res.status} ${res.statusText}`;
      if (text) {
        try {
          const parsed = JSON.parse(text) as { error?: string };
          if (parsed.error) msg = parsed.error;
        } catch {
          msg = text;
        }
      }
      throw new ApiError(msg, res.status);
    }
  },

  // Permanently remove a collector. Refused server-side if any live
  // (non-tombstoned) devices still reference it — the schema cascades
  // through devices → telemetry, so the guardrail prevents an accidental
  // history wipe. Caller can retry after deleting/moving the devices.
  deleteCollector: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/collectors/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      let msg = `${res.status} ${res.statusText}`;
      if (body) {
        try {
          const parsed = JSON.parse(body) as { error?: string };
          if (parsed.error) msg = parsed.error;
        } catch {
          msg = body;
        }
      }
      throw new ApiError(msg, res.status);
    }
  },

  listAdapters: (signal?: AbortSignal) =>
    request<AdapterInfo[]>("/api/v1/adapters", { signal }),

  getAdapterLibrary: (signal?: AbortSignal) =>
    request<AdapterLibrary>("/api/v1/adapter-library", { signal }),

  // Involve only: switch an adapter on or off for the current customer.
  // Switching off is refused (409) while devices use it or the integration
  // is connected.
  setAdapterEnabled: (id: string, enabled: boolean) =>
    request<{ id: string; enabled: boolean; in_use: number }>(
      `/api/v1/adapter-library/${encodeURIComponent(id)}`,
      { method: "PUT", body: JSON.stringify({ enabled }) }
    ),

  listRegions: (signal?: AbortSignal) =>
    request<NamedRow[]>("/api/v1/regions", { signal }),

  listLocations: (signal?: AbortSignal) =>
    request<NamedRow[]>("/api/v1/locations", { signal }),

  listBuildings: (signal?: AbortSignal) =>
    request<BuildingRow[]>("/api/v1/buildings", { signal }),

  listRooms: (signal?: AbortSignal) =>
    request<NamedRow[]>("/api/v1/rooms", { signal }),

  // Assets — CMDB. filters is an optional dict of query params; any
  // provided keys go on the URL as-is. Backend expects lowercase snake_case
  // keys (room_id, building_id, category, status, unplaced, q).
  listAssets: (
    filters?: Record<string, string | undefined>,
    signal?: AbortSignal
  ) => {
    const qs = new URLSearchParams();
    for (const [k, v] of Object.entries(filters ?? {})) {
      if (v !== undefined && v !== "") qs.set(k, v);
    }
    const query = qs.toString();
    return request<AssetRow[]>(
      `/api/v1/assets${query ? `?${query}` : ""}`,
      { signal }
    );
  },

  getAsset: (id: string, signal?: AbortSignal) =>
    request<AssetRow>(`/api/v1/assets/${encodeURIComponent(id)}`, { signal }),

  createAsset: (body: CreateAssetBody) =>
    request<{ id: string }>("/api/v1/assets", {
      method: "POST",
      body: JSON.stringify(body),
    }),

  updateAsset: (id: string, body: UpdateAssetBody) =>
    request<{ id: string }>(`/api/v1/assets/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
    }),

  deleteAsset: (id: string) =>
    request<void>(`/api/v1/assets/${encodeURIComponent(id)}`, {
      method: "DELETE",
    }),

  // Asset CSV round-trip. exportAssetsCSV returns the raw text so the
  // caller can either offer a download or diff it. importAssets streams
  // a File via multipart; on validation error the backend still returns
  // JSON with per-row detail (status 400) which fetch surfaces as
  // ApiError — the caller catches, parses, and shows the errors.
  exportAssetsCSV: async (signal?: AbortSignal): Promise<string> => {
    const res = await fetch(`${API_BASE}/api/v1/assets/export.csv`, {
      headers: authHeaders(),
      signal,
      cache: "no-store",
    });
    if (!res.ok) {
      if (res.status === 401) handle401IfSessionDeath("/api/v1/assets/export.csv");
      const body = await res.text().catch(() => "");
      throw new ApiError(
        `${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
        res.status
      );
    }
    return res.text();
  },

  // GDPR data requests. The export returns a ZIP; filename comes from
  // Content-Disposition (access-request-<date>.zip).
  privacyAccessExport: (email: string): Promise<PrivacyDownload> =>
    privacyDownload("/api/v1/privacy/access-export", { email }),

  helpdeskPrivacyAccessExport: (
    email: string,
    target: { customerId?: string; vendor?: boolean }
  ): Promise<PrivacyDownload> =>
    privacyDownload("/api/v1/helpdesk/privacy/access-export", {
      ...(target.vendor ? { vendor: true } : { customer_id: target.customerId }),
      email,
    }),

  // Customer offboarding (Involve staff only).
  offboardCustomer: (id: string, confirm: string) =>
    request<OffboardResult>(
      `/api/v1/helpdesk/customers/${encodeURIComponent(id)}/offboard`,
      { method: "POST", body: JSON.stringify({ confirm }) }
    ),

  cancelOffboarding: (id: string) =>
    request<{ customer_id: string; status: string }>(
      `/api/v1/helpdesk/customers/${encodeURIComponent(id)}/cancel-offboarding`,
      { method: "POST" }
    ),

  // Every download is recorded against the offboarding by the cloud.
  downloadCustomerExport: (id: string): Promise<PrivacyDownload> =>
    blobDownload(
      `/api/v1/helpdesk/customers/${encodeURIComponent(id)}/export.zip`,
      { method: "GET" },
      `customer-export-${new Date().toISOString().slice(0, 10)}.zip`
    ),

  listDeletions: (signal?: AbortSignal) =>
    request<DeletionItem[]>("/api/v1/helpdesk/deletions", { signal }),

  downloadDeletionCSV: (id: string): Promise<PrivacyDownload> =>
    blobDownload(
      `/api/v1/helpdesk/deletions/${encodeURIComponent(id)}.csv`,
      { method: "GET" },
      `deletion-certificate-${id}.csv`
    ),

  privacyErase: (req: EraseRequest, signal?: AbortSignal) =>
    request<EraseResult>("/api/v1/privacy/erase", {
      method: "POST",
      body: JSON.stringify(req),
      signal,
    }),

  helpdeskPrivacyErase: (
    req: EraseRequest,
    target: { customerId?: string; vendor?: boolean },
    signal?: AbortSignal
  ) =>
    request<EraseResult>("/api/v1/helpdesk/privacy/erase", {
      method: "POST",
      body: JSON.stringify({
        ...(target.vendor ? { vendor: true } : { customer_id: target.customerId }),
        ...req,
      }),
      signal,
    }),

  importAssets: async (
    file: File
  ): Promise<{
    processed: number;
    created: number;
    updated: number;
    errors: { row: number; asset_tag?: string; message: string }[];
  }> => {
    const form = new FormData();
    form.append("file", file);
    const res = await fetch(`${API_BASE}/api/v1/assets/import`, {
      method: "POST",
      headers: authHeaders(), // NB: no Content-Type — fetch sets multipart boundary
      body: form,
      cache: "no-store",
    });
    // Both 200 and 400 return the same JSON shape (400 carries row
    // errors, 200 means clean). Anything else is a real failure.
    if (res.status !== 200 && res.status !== 400) {
      if (res.status === 401) handle401IfSessionDeath("/api/v1/assets/import");
      const body = await res.text().catch(() => "");
      throw new ApiError(
        `${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
        res.status
      );
    }
    return res.json();
  },

  createRegion: (
    name: string,
    opts?: { business_unit_id?: string },
    signal?: AbortSignal
  ) =>
    request<{ id: string; name: string }>("/api/v1/regions", {
      method: "POST",
      body: JSON.stringify({
        name,
        ...(opts?.business_unit_id
          ? { business_unit_id: opts.business_unit_id }
          : {}),
      }),
      signal,
    }),

  createLocation: (region_id: string, name: string, signal?: AbortSignal) =>
    request<{ id: string; name: string }>("/api/v1/locations", {
      method: "POST",
      body: JSON.stringify({ region_id, name }),
      signal,
    }),

  createBuilding: (
    body: {
      location_id: string;
      name: string;
      address?: string;
      timezone?: string;
      latitude?: number;
      longitude?: number;
    },
    signal?: AbortSignal
  ) =>
    request<{ id: string; name: string }>("/api/v1/buildings", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  createRoom: (building_id: string, name: string, signal?: AbortSignal) =>
    request<{ id: string; name: string }>("/api/v1/rooms", {
      method: "POST",
      body: JSON.stringify({ building_id, name }),
      signal,
    }),

  updateRegion: (
    id: string,
    body: { name?: string; business_unit_id?: string | null },
    signal?: AbortSignal
  ) =>
    request<{ id: string; name: string }>(
      `/api/v1/regions/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify(body), signal }
    ),

  updateLocation: (id: string, name: string, signal?: AbortSignal) =>
    request<{ id: string; name: string }>(
      `/api/v1/locations/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify({ name }), signal }
    ),

  updateBuilding: (
    id: string,
    body: {
      name?: string;
      address?: string;
      timezone?: string;
      latitude?: number;
      longitude?: number;
      clear_coords?: boolean;
    },
    signal?: AbortSignal
  ) =>
    request<{ id: string }>(`/api/v1/buildings/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  updateRoom: (id: string, name: string, signal?: AbortSignal) =>
    request<{ id: string; name: string }>(
      `/api/v1/rooms/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify({ name }), signal }
    ),

  // Business Unit CRUD — optional top-of-hierarchy tier. Gated backend-
  // side on business_unit.crud AND the tenant flag; the portal only
  // surfaces these controls when Branding.business_units_enabled is true.
  listIntegrations: (signal?: AbortSignal) =>
    request<Integration[]>("/api/v1/integrations", { signal }),

  testLens: (body: LensCredentials, signal?: AbortSignal) =>
    request<{ accounts: LensAccount[] }>("/api/v1/integrations/poly_lens/test", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  saveLens: (body: LensSaveBody, signal?: AbortSignal) =>
    request<void>("/api/v1/integrations/poly_lens", {
      method: "PUT",
      body: JSON.stringify(body),
      signal,
    }),

  disconnectLens: (signal?: AbortSignal) =>
    request<void>("/api/v1/integrations/poly_lens", { method: "DELETE", signal }),

  listLensDevices: (q?: string, signal?: AbortSignal) =>
    request<LensDevicesResult>(
      `/api/v1/integrations/poly_lens/devices${q ? `?q=${encodeURIComponent(q)}` : ""}`,
      { signal }
    ),

  testNeat: (body: NeatCredentials, signal?: AbortSignal) =>
    request<NeatTestResult>("/api/v1/integrations/neat_pulse/test", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  saveNeat: (body: NeatCredentials, signal?: AbortSignal) =>
    request<void>("/api/v1/integrations/neat_pulse", {
      method: "PUT",
      body: JSON.stringify(body),
      signal,
    }),

  disconnectNeat: (signal?: AbortSignal) =>
    request<void>("/api/v1/integrations/neat_pulse", { method: "DELETE", signal }),

  listNeatDevices: (q?: string, signal?: AbortSignal) =>
    request<NeatDevicesResult>(
      `/api/v1/integrations/neat_pulse/devices${q ? `?q=${encodeURIComponent(q)}` : ""}`,
      { signal }
    ),

  listRoomTags: (signal?: AbortSignal) =>
    request<RoomTag[]>("/api/v1/room-tags", { signal }),

  createRoomTag: (body: RoomTagBody, signal?: AbortSignal) =>
    request<{ id: string; name: string }>("/api/v1/room-tags", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateRoomTag: (id: string, body: RoomTagBody, signal?: AbortSignal) =>
    request<void>(`/api/v1/room-tags/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteRoomTag: (id: string, signal?: AbortSignal) =>
    request<{ id: string; rooms_untagged: number }>(
      `/api/v1/room-tags/${encodeURIComponent(id)}`,
      { method: "DELETE", signal }
    ),

  // Replaces a room's tags with exactly these.
  setRoomTags: (roomID: string, tagIDs: string[], signal?: AbortSignal) =>
    request<{ room_id: string; tags: string[] }>(
      `/api/v1/rooms/${encodeURIComponent(roomID)}/tags`,
      { method: "PUT", body: JSON.stringify({ tag_ids: tagIDs }), signal }
    ),

  // Puts one tag on, or takes it off, many rooms.
  bulkRoomTag: (
    tagID: string,
    change: { add?: string[]; remove?: string[] },
    signal?: AbortSignal
  ) =>
    request<{ added: number; removed: number }>(
      `/api/v1/room-tags/${encodeURIComponent(tagID)}/rooms`,
      { method: "POST", body: JSON.stringify(change), signal }
    ),

  // CSV of building, room, tags (and optionally region, location).
  // 400 carries row errors in the same shape as 200, as importAssets.
  importRoomTags: async (file: File): Promise<RoomTagImportResult> => {
    const form = new FormData();
    form.append("file", file);
    const res = await fetch(`${API_BASE}/api/v1/room-tags/import`, {
      method: "POST",
      headers: authHeaders(), // NB: no Content-Type — fetch sets multipart boundary
      body: form,
      cache: "no-store",
    });
    if (res.status !== 200 && res.status !== 400) {
      if (res.status === 401) handle401IfSessionDeath("/api/v1/room-tags/import");
      const body = await res.text().catch(() => "");
      throw new ApiError(
        `${res.status} ${res.statusText}${body ? `: ${body}` : ""}`,
        res.status
      );
    }
    return res.json();
  },

  listBusinessUnits: (signal?: AbortSignal) =>
    request<BusinessUnit[]>("/api/v1/business-units", { signal }),

  createBusinessUnit: (body: CreateBusinessUnitBody, signal?: AbortSignal) =>
    request<{ id: string; name: string }>("/api/v1/business-units", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateBusinessUnit: (
    id: string,
    body: UpdateBusinessUnitBody,
    signal?: AbortSignal
  ) =>
    request<void>(`/api/v1/business-units/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteBusinessUnit: (id: string, signal?: AbortSignal) =>
    request<{ id: string; regions_orphaned: number }>(
      `/api/v1/business-units/${encodeURIComponent(id)}`,
      { method: "DELETE", signal }
    ),

  // Vendor-only admin toggle for the tenant BU flag. Callable only by
  // vendor admins acting scoped into the customer (RequireVendorAdmin +
  // withTenant on the backend). Returns the applied state so the caller
  // can update local UI without a re-fetch.
  setCustomerBusinessUnitsEnabled: (
    customerID: string,
    enabled: boolean,
    signal?: AbortSignal
  ) =>
    request<{ customer_id: string; business_units_enabled: boolean }>(
      `/api/v1/admin/customers/${encodeURIComponent(customerID)}/business-units-enabled`,
      {
        method: "POST",
        body: JSON.stringify({ enabled }),
        signal,
      }
    ),

  // Hierarchy deletes — cascade down (region → location → building → room),
  // devices in affected rooms are orphaned (room_id set to NULL, device row
  // preserved). The cloud's audit metadata captures the cascade counts.
  deleteHierarchy: async (
    kind: "regions" | "locations" | "buildings" | "rooms",
    id: string,
    signal?: AbortSignal
  ): Promise<void> => {
    const res = await fetch(`${API_BASE}/api/v1/${kind}/${encodeURIComponent(id)}`, {
      method: "DELETE",
      headers: authHeaders(),
      signal,
      cache: "no-store",
    });
    if (!res.ok) {
      let body = "";
      try {
        body = await res.text();
      } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  createDevice: (body: CreateDeviceBody | CreateLensDeviceBody | CreateNeatDeviceBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/devices", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  // Move devices to another collector. All-or-nothing: a reported ID
  // already used on the target rejects the whole move with MoveError
  // listing the clashes.
  moveDevices: (deviceIDs: string[], targetCollectorID: string) =>
    moveRequest("/api/v1/devices/move", {
      device_ids: deviceIDs,
      target_collector_id: targetCollectorID,
    }),

  // Hand a collector group's devices to this machine (warm standby).
  // The current active machine stops first; this one starts ~10s later.
  makeCollectorActive: (id: string) =>
    request<{ state: string }>(
      `/api/v1/collectors/${encodeURIComponent(id)}/make-active`,
      { method: "POST" }
    ),

  // Ask a collector to update itself to the release bundled with the
  // cloud. 409 with a reason when it can't (blocked, up to date, busy).
  requestCollectorUpdate: (id: string) =>
    request<{ state: string; version: string }>(
      `/api/v1/collectors/${encodeURIComponent(id)}/update`,
      { method: "POST" }
    ),

  // Request the update for every collector that can take it.
  requestAllCollectorUpdates: () =>
    request<{ requested: number }>("/api/v1/collectors/update-all", {
      method: "POST",
    }),

  // Move every device on a collector to another one — used after
  // enrolling replacement hardware as a new collector.
  replaceCollector: (id: string, targetCollectorID: string) =>
    moveRequest(`/api/v1/collectors/${encodeURIComponent(id)}/replace`, {
      target_collector_id: targetCollectorID,
    }),

  updateDevice: (id: string, body: UpdateDeviceBody, signal?: AbortSignal) =>
    request<{ id: string; updated: string }>(
      `/api/v1/devices/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify(body), signal }
    ),

  deleteDevice: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/devices/${encodeURIComponent(id)}`,
      {
        method: "DELETE",
        headers: authHeaders(),
        signal,
        cache: "no-store",
      }
    );
    if (!res.ok) {
      let body = "";
      try {
        body = await res.text();
      } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  // -- alerts ------------------------------------------------------------------

  listAlerts: (
    params: { status?: string; limit?: number } = {},
    signal?: AbortSignal
  ) => {
    const qs = new URLSearchParams();
    if (params.status) qs.set("status", params.status);
    if (params.limit) qs.set("limit", String(params.limit));
    const q = qs.toString();
    return request<AlertItem[]>(`/api/v1/alerts${q ? `?${q}` : ""}`, { signal });
  },

  alertsSummary: (signal?: AbortSignal) =>
    request<AlertsSummary>("/api/v1/alerts/summary", { signal }),

  acknowledgeAlert: (id: string, signal?: AbortSignal) =>
    request<{ id: string; status: string }>(
      `/api/v1/alerts/${encodeURIComponent(id)}/acknowledge`,
      { method: "POST", signal }
    ),

  resolveAlert: (id: string, signal?: AbortSignal) =>
    request<{ id: string; status: string }>(
      `/api/v1/alerts/${encodeURIComponent(id)}/resolve`,
      { method: "POST", signal }
    ),

  listNotificationChannels: (signal?: AbortSignal) =>
    request<NotificationChannel[]>("/api/v1/notifications/channels", { signal }),

  createNotificationChannel: (body: NotificationChannelBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/notifications/channels", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateNotificationChannel: (
    id: string,
    body: NotificationChannelBody,
    signal?: AbortSignal
  ) =>
    request<{ id: string }>(
      `/api/v1/notifications/channels/${encodeURIComponent(id)}`,
      { method: "PATCH", body: JSON.stringify(body), signal }
    ),

  deleteNotificationChannel: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/notifications/channels/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  testNotificationChannel: (id: string, signal?: AbortSignal) =>
    request<{ status: string }>(
      `/api/v1/notifications/channels/${encodeURIComponent(id)}/test`,
      { method: "POST", signal }
    ),

  // -- reports -----------------------------------------------------------------

  // Each report takes an optional room tag id: only rooms with that tag.
  deviceUptimeReport: (days: number, signal?: AbortSignal, tag?: string) =>
    request<DeviceUptimeRow[]>(
      `/api/v1/reports/device-uptime?days=${days}${tagParam(tag)}`,
      { signal }
    ),

  deviceEventsReport: (days: number, signal?: AbortSignal, tag?: string) =>
    request<DeviceEventsRow[]>(
      `/api/v1/reports/device-events?days=${days}${tagParam(tag)}`,
      { signal }
    ),

  warrantyReport: (signal?: AbortSignal, tag?: string) =>
    request<WarrantyRow[]>(`/api/v1/reports/warranty?${tagParam(tag).slice(1)}`, { signal }),

  roomUsageReport: (days: number, signal?: AbortSignal, tag?: string) =>
    request<RoomUsageRow[]>(
      `/api/v1/reports/room-usage?days=${days}${tagParam(tag)}`,
      { signal }
    ),

  powerReport: (days: number, signal?: AbortSignal, tag?: string) =>
    request<PowerRow[]>(`/api/v1/reports/power?days=${days}${tagParam(tag)}`, { signal }),

  // reportCSVUrl builds the URL for a downloadable CSV including the bearer
  // token as a query param. Used directly in <a download> so the browser
  // handles the file save dialog. Warranty ignores `days` (lifetime state).
  reportCSVUrl: (
    kind:
      | "device-uptime"
      | "device-events"
      | "warranty"
      | "room-usage"
      | "power",
    days: number,
    tag?: string
  ): string => {
    const tok = currentToken();
    const auth = (tok ? `&token=${encodeURIComponent(tok)}` : "") + tagParam(tag);
    // Warranty is a lifetime state — no window param.
    if (kind === "warranty") {
      return `${API_BASE}/api/v1/reports/warranty?format=csv${auth}`;
    }
    return `${API_BASE}/api/v1/reports/${kind}?days=${days}&format=csv${auth}`;
  },

  // -- audit -------------------------------------------------------------------

  listAudit: (
    params: { targetKind?: string; targetId?: string; limit?: number } = {},
    signal?: AbortSignal
  ) => {
    const qs = new URLSearchParams();
    if (params.targetKind) qs.set("target_kind", params.targetKind);
    if (params.targetId) qs.set("target_id", params.targetId);
    if (params.limit) qs.set("limit", String(params.limit));
    const q = qs.toString();
    return request<AuditEntry[]>(`/api/v1/audit${q ? `?${q}` : ""}`, { signal });
  },

  metrics: (signal?: AbortSignal) => requestText("/metrics", { signal }),

  // -- users (customer tenant, admin-scoped) -----------------------------------
  //
  // Vendor callers can act on any customer by setting the scope in the user-
  // menu picker — the api client sends X-Customer-Scope automatically. Non-
  // vendor callers can only see their own tenant's users.

  listUsers: (signal?: AbortSignal) =>
    request<UserRow[]>("/api/v1/users", { signal }),

  createUser: (body: CreateUserBody, signal?: AbortSignal) =>
    request<{ id: string; invite_sent?: boolean; invite_error?: string }>("/api/v1/users", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  // Emails the user a fresh set-password link (valid 7 days); earlier
  // links stop working.
  inviteUser: (id: string, signal?: AbortSignal) =>
    request<void>(`/api/v1/users/${encodeURIComponent(id)}/invite`, {
      method: "POST",
      signal,
    }),

  updateUser: (id: string, body: UpdateUserBody, signal?: AbortSignal) =>
    request<{ id: string }>(`/api/v1/users/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  resetUserPassword: async (
    id: string,
    new_password: string,
    signal?: AbortSignal
  ): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/users/${encodeURIComponent(id)}/reset-password`,
      {
        method: "POST",
        headers: { "Content-Type": "application/json", ...authHeaders() },
        body: JSON.stringify({ new_password }),
        signal,
        cache: "no-store",
      }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  deleteUser: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/users/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  // -- helpdesk customer create (vendor-only) ----------------------------------

  createCustomer: (body: CreateCustomerBody, signal?: AbortSignal) =>
    request<CreateCustomerResponse>("/api/v1/helpdesk/customers", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  // Update an existing customer (helpdesk-only). Sends only the keys the
  // caller cares about — the server treats absent keys as "no change".
  updateCustomer: (
    id: string,
    body: UpdateCustomerBody,
    signal?: AbortSignal
  ) =>
    request<void>(`/api/v1/helpdesk/customers/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  // -- roles (per-tenant catalogue) --------------------------------------------

  listRoles: (signal?: AbortSignal) =>
    request<RoleRow[]>("/api/v1/roles", { signal }),

  getRole: (id: string, signal?: AbortSignal) =>
    request<RoleRow>(`/api/v1/roles/${encodeURIComponent(id)}`, { signal }),

  createRole: (body: CreateRoleBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/roles", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateRole: (id: string, body: UpdateRoleBody, signal?: AbortSignal) =>
    request<{ id: string }>(`/api/v1/roles/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteRole: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/roles/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  // -- Entra group -> role mappings (M3) ----------------------------------------
  //
  // Two scopes: customer (a customer admin manages mappings for their own
  // tenant, or a vendor acting-as-customer does it for them) and vendor
  // (helpdesk staff manage helpdesk-tenant mappings). Signatures mirror
  // the roles CRUD so the settings UI can reuse patterns.

  listRoleMappings: (signal?: AbortSignal) =>
    request<RoleMappingRow[]>("/api/v1/role-mappings", { signal }),

  createRoleMapping: (body: CreateRoleMappingBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/role-mappings", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateRoleMapping: (id: string, body: UpdateRoleMappingBody, signal?: AbortSignal) =>
    request<void>(`/api/v1/role-mappings/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteRoleMapping: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/role-mappings/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  listVendorRoleMappings: (signal?: AbortSignal) =>
    request<RoleMappingRow[]>("/api/v1/vendor-role-mappings", { signal }),

  createVendorRoleMapping: (body: CreateRoleMappingBody, signal?: AbortSignal) =>
    request<{ id: string }>("/api/v1/vendor-role-mappings", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  updateVendorRoleMapping: (id: string, body: UpdateRoleMappingBody, signal?: AbortSignal) =>
    request<void>(`/api/v1/vendor-role-mappings/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteVendorRoleMapping: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/vendor-role-mappings/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  // -- vendor-tenant user management (M3.1) -----------------------------------
  //
  // Sibling to the customer /users CRUD but scoped to the single vendor
  // tenant. No create — new vendor users come from Entra JIT.

  listVendorUsers: (signal?: AbortSignal) =>
    request<VendorUserRow[]>("/api/v1/helpdesk/users", { signal }),

  updateVendorUser: (id: string, body: UpdateVendorUserBody, signal?: AbortSignal) =>
    request<void>(`/api/v1/helpdesk/users/${encodeURIComponent(id)}`, {
      method: "PATCH",
      body: JSON.stringify(body),
      signal,
    }),

  deleteVendorUser: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/helpdesk/users/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },

  // -- vendor break-glass sign-in links (M4.1) --------------------------------
  //
  // Both endpoints return {url, expires_at}. Vendor-only server-side —
  // the customer path enforces IsVendor + a customer_id in the caller's
  // scope; vendor path is behind RequireVendor at the mux. Backend
  // rate-limits with a 5-second cooldown per user so a double-click
  // surfaces a 500 with "just issued a link" — the UI can retry a
  // moment later, but usually the first successful mint is what the
  // caller wants anyway.

  issueMagicLink: (userID: string, signal?: AbortSignal) =>
    request<{ url: string; expires_at: string }>(
      `/api/v1/users/${encodeURIComponent(userID)}/magic-link`,
      { method: "POST", signal }
    ),

  issueVendorMagicLink: (userID: string, signal?: AbortSignal) =>
    request<{ url: string; expires_at: string }>(
      `/api/v1/helpdesk/users/${encodeURIComponent(userID)}/magic-link`,
      { method: "POST", signal }
    ),

  // -- public API tokens ------------------------------------------------------
  //
  // Portal-side management of the /pub/v1 integration API keys. The raw
  // secret is returned exactly once by createAPIToken; the list never
  // includes it (only token_prefix is safe to display). Revoke is
  // soft-delete so the row stays for audit + history.

  listAPITokens: (signal?: AbortSignal) =>
    request<APITokenRow[]>("/api/v1/api-tokens", { signal }),

  createAPIToken: (body: CreateAPITokenBody, signal?: AbortSignal) =>
    request<CreateAPITokenResponse>("/api/v1/api-tokens", {
      method: "POST",
      body: JSON.stringify(body),
      signal,
    }),

  revokeAPIToken: async (id: string, signal?: AbortSignal): Promise<void> => {
    const res = await fetch(
      `${API_BASE}/api/v1/api-tokens/${encodeURIComponent(id)}`,
      { method: "DELETE", headers: authHeaders(), signal, cache: "no-store" }
    );
    if (!res.ok) {
      let body = "";
      try { body = await res.text(); } catch {}
      throw new ApiError(`${res.status} ${res.statusText}${body ? `: ${body}` : ""}`, res.status);
    }
  },
};

export { ApiError };
