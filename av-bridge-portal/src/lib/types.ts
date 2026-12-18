export type DeviceStatus = "online" | "offline" | "unknown" | "switched_off";

export type DeviceType =
  | "display"
  | "projector"
  | "conferencing"
  | "audio"
  | "camera"
  | "control"
  | "power"
  | "avoip"
  | "touch_panel"
  | "teams_room"
  | "zoom_room";

// Every device category, in the order pickers list them, with its label.
// Mirrors allowedTypes in the cloud (portalapi/admin_handlers.go) and the
// bridge's config validation.
export const DEVICE_TYPES: DeviceType[] = ["display", "projector", "conferencing", "audio", "camera", "control", "avoip", "power", "touch_panel", "teams_room", "zoom_room"];

// Room systems (Teams Rooms, Zoom Rooms): they get the room cards and pills
// rather than the Collector telemetry grid and commands.
export const ROOM_SYSTEM_TYPES: DeviceType[] = ["teams_room", "zoom_room"];
export const isRoomSystemType = (t: string | undefined | null): boolean =>
  t === "teams_room" || t === "zoom_room";

// Devices read from a vendor cloud (no Collector).
export type CloudSource = "poly_lens" | "neat_pulse";
export const CLOUD_SOURCE_LABELS: Record<CloudSource, string> = {
  poly_lens: "Poly Lens",
  neat_pulse: "Neat Pulse",
};
export const isCloudSource = (s: string | undefined | null): s is CloudSource =>
  s === "poly_lens" || s === "neat_pulse";

export const DEVICE_TYPE_LABELS: Record<DeviceType, string> = {
  display: "Display",
  projector: "Projector",
  conferencing: "Conferencing",
  audio: "Audio",
  camera: "Camera",
  control: "Control",
  avoip: "AV-over-IP",
  touch_panel: "Touch panel",
  power: "Power",
  teams_room: "Microsoft Teams Room",
  zoom_room: "Zoom Room",
};

export interface DeviceIntegration {
  provider: string;
  external_name: string;
  account_name: string;
  tag_state: string;
}

export interface DeviceSummary {
  id: string;
  name: string;
  type: DeviceType;
  protocol: string;
  location: string;
  region?: string;
  location_name?: string;
  building?: string;
  room_id?: string | null;
  collector_id?: string | null;
  // "collector" (polled by a Collector), "poly_lens" or "neat_pulse" (read
  // from that vendor cloud by the cloud; no Collector). platform is set for
  // Teams/Zoom Rooms (a Collector reads Windows ones directly, protocol
  // mtr_windows); integration for vendor-cloud devices.
  source?: "collector" | CloudSource;
  platform?: "windows" | "android" | null;
  integration?: DeviceIntegration | null;
  // Derived status of the device's collector. When status="unknown"
  // AND collector_status="offline", the UI shows a "Collector offline"
  // pill so the operator knows the collector is the reason we can't
  // see the device (versus "device never polled" or "device reported
  // unknown").
  collector_status?: "online" | "offline" | "unknown";
  address?: string;
  status: DeviceStatus;
  // The device's own power state as its adapter reports it (e.g. Sony
  // "active" / "standby"), when it reports one. See PowerBadge.
  power_status?: string;
  // A codec's calls as its adapter reports them, when it does: the number
  // of calls, and the first call's state ("idle", "connected",
  // "ringing"...). See CallBadge.
  active_calls?: number;
  call_state?: string;
  tags?: Record<string, string>;
  // Adapter-declared capabilities. Populated by the ingest handler
  // from the bridge's per-device Capabilities() output. Used by the
  // routine builder palette to gate step types.
  capabilities?: {
    power: { on: boolean; off: boolean };
    commands?: string[];
    metrics?: string[];
    // DSP block names from the device's running design (Tesira), offered
    // in the device form's command and reading helpers.
    instance_tags?: string[];
  };
}

export interface Subscription {
  tag: string;
  attribute: string;
  channel: number;
  label: string;
  rate?: number;
  // Mode: "subscribe" (default, push) or "poll" (adapter queries the
  // block on every Poll cycle). Only certain adapters honour "poll" —
  // Tesira does; others treat it as subscribe.
  mode?: "subscribe" | "poll";
}

// DeviceAssetInput carries the standard CMDB asset fields when the caller
// wants to create-or-patch the linked asset alongside a device write.
// Mirrors the backend's deviceAssetInput struct in admin_handlers.go. All
// fields optional; any non-empty triggers the create-or-patch path.
export interface DeviceAssetInput {
  asset_tag?: string;
  category?: string;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  status?: string;
  purchase_date?: string;
  warranty_end?: string;
  notes?: string;
}

// DeviceDetail returns the full editable config (creds excluded — write-only).
// The fields beyond DeviceSummary are what the edit form needs to pre-fill.
// asset (embedded) is present when this device is linked to a CMDB row —
// lets the edit form fill its Physical inventory section without a
// second /assets fetch.
export interface DeviceDetail extends DeviceSummary {
  collector_id?: string | null;
  // When the device last answered its Collector ("Last contacted").
  // Absent when it hasn't within the records kept.
  last_online_at?: string;
  room_id?: string | null;
  asset_id?: string | null;
  asset?: DeviceAssetInput;
  reported_id: string;
  // Inventory columns, null when unknown (filled by Poly Lens or ingest).
  make?: string | null;
  model?: string | null;
  serial_number?: string | null;
  firmware_version?: string | null;
  mac_address?: string | null;
  ip_address?: string;
  baud_rate?: number;
  poll_rate_seconds?: number;
  // Nameplate power rating. Nullable — operator populates over time. On the
  // create/update wire both are number|undefined (undefined = leave alone).
  power_watts_on?: number;
  power_watts_standby?: number;
  commands?: Record<string, string>;
  subscriptions?: Subscription[];
}

// Wire shape for POST /api/v1/devices — collector_id + reported_id required.
export interface CreateDeviceBody {
  collector_id: string;
  reported_id: string;
  name?: string;
  type?: string;
  protocol?: string;
  address?: string;
  baud_rate?: number;
  username?: string;
  password?: string;
  poll_rate_seconds?: number;
  power_watts_on?: number;
  power_watts_standby?: number;
  commands?: Record<string, string>;
  tags?: Record<string, string>;
  subscriptions?: Subscription[];
  room_id?: string;
  asset_id?: string;
  asset?: DeviceAssetInput;
  // "windows" for a Teams Room the Collector reads directly (type
  // teams_room, protocol mtr_windows); omitted for every other device.
  platform?: "windows";
}

// Wire shape for POST /api/v1/devices with source "poly_lens": a Teams Room
// read from Poly Lens. No Collector, protocol, address or credentials.
export interface CreateLensDeviceBody {
  source: "poly_lens";
  type: "teams_room";
  platform: "windows" | "android";
  external_id: string;
  name: string;
  room_id?: string;
}

// Wire shape for POST /api/v1/devices with source "neat_pulse": a room's
// main Neat unit read from Neat Pulse (Android). The type follows the Pulse
// primary mode; it is sent only when Pulse doesn't give one.
export interface CreateNeatDeviceBody {
  source: "neat_pulse";
  type?: "teams_room" | "zoom_room";
  external_id: string;
  name: string;
  room_id?: string;
}

// PATCH body. Every field optional — only the ones present are written.
// password: blank string clears, omit-field leaves alone.
export type UpdateDeviceBody = Partial<Omit<CreateDeviceBody, "collector_id" | "reported_id" | "platform">>;

export interface CollectorSummary {
  id: string;
  bridge_collector_id: string;
  name: string;
  building_name?: string;
  status: string;
  last_seen_at?: string;
  device_count: number;
  bridge_version?: string;
  bridge_build_time?: string;
  // Human-readable OS + arch descriptor reported by the bridge (e.g.
  // "Ubuntu 22.04.4 LTS (linux/amd64)"). Empty on pre-1.0.9 bridges.
  bridge_os?: string;
  last_config_pull_at?: string;
  config_sync_status: "current" | "stale" | "unknown";

  // Self-update. latest_version is the collector release bundled with
  // the cloud; update_available is true when this collector can take it
  // now, otherwise update_blocker says why ("up to date" when current).
  latest_version?: string;
  update_available: boolean;
  update_blocker?: string;
  update_state: CollectorUpdateState;
  update_target_version?: string;
  update_message?: string;
  update_state_at?: string;
  // Daily automatic update window start, "HH:MM" in time_zone; absent
  // when updates are manual only.
  update_window?: string;
  time_zone: string;

  // Warm standby. standby_for / standby_for_name are set on a standby.
  // ha_role is "active" or "standby" for machines in a group (a primary
  // with standbys, or a standby); absent for a collector on its own.
  standby_for?: string;
  standby_for_name?: string;
  ha_role?: "active" | "standby";
}

export type CollectorUpdateState =
  | "idle"
  | "requested"
  | "in_progress"
  | "succeeded"
  | "failed"
  | "rolled_back";

// UpdateCollectorBody — PATCH shape. Every field optional; only fields
// present in the payload are written.
export interface UpdateCollectorBody {
  name?: string;
  // "HH:MM" opens a daily 2-hour automatic update window; "" turns
  // automatic updates off.
  update_window?: string;
}

// Collector-enrollment (M-collector-enroll v1). Create pre-provisions
// a row + mints a token; reissue mints a fresh token for an existing
// row without changing its stable identity or HMAC secret.
export interface CreateCollectorBody {
  name: string;
  building_id?: string | null;
  bridge_collector_id?: string;
  // Makes the new collector a warm standby for this collector id.
  standby_for?: string;
}

export interface CreateCollectorResponse {
  id: string;
  bridge_collector_id: string;
  enrollment_token: string;
  expires_at: string;
}

export interface EnrollmentTokenResponse {
  enrollment_token: string;
  expires_at: string;
}

// Result of moving devices between collectors. unchanged counts devices
// that were already on the target.
export interface MoveResult {
  moved: number;
  unchanged: number;
}

export interface MoveConflict {
  device_id: string;
  reported_id: string;
  name?: string;
}

export interface NamedRow {
  id: string;
  name: string;
  parent_id?: string;
  // Rooms only: the ids of the room's tags (see RoomTag).
  tag_ids?: string[];
}

// AssetStatus + AssetCategory mirror the backend's allowlists in
// portalapi/assets.go. Keep both in sync when adding new options.
export type AssetStatus = "in_service" | "in_storage" | "retired" | "in_repair";
export type AssetCategory =
  | "display"
  | "camera"
  | "audio"
  | "conferencing"
  | "control_panel"
  | "touch_panel"
  | "cable"
  | "mount"
  | "rack"
  | "remote"
  | "microphone"
  | "speaker"
  | "projector"
  | "screen"
  | "computer"
  | "furniture"
  | "storage"
  | "other";

export interface AssetRow {
  id: string;
  asset_tag?: string;
  name: string;
  category: AssetCategory;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  status: AssetStatus;
  room_id?: string | null;
  room?: string;
  building?: string;
  location?: string;
  region?: string;
  purchase_date?: string;
  warranty_end?: string;
  notes?: string;
  device_id?: string | null;
  created_at: string;
  updated_at: string;
}

export interface CreateAssetBody {
  name: string;
  category: AssetCategory;
  asset_tag?: string;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  status?: AssetStatus;
  room_id?: string;
  purchase_date?: string;
  warranty_end?: string;
  notes?: string;
}

export interface UpdateAssetBody {
  name?: string;
  category?: AssetCategory;
  asset_tag?: string;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  status?: AssetStatus;
  room_id?: string;
  purchase_date?: string;
  warranty_end?: string;
  notes?: string;
}

// BuildingRow extends NamedRow with the optional address, timezone, and
// geographic coords the buildings list endpoint returns alongside the
// shared fields. Keeping it separate so the simpler tables don't grow
// phantom optional columns.
export interface BuildingRow extends NamedRow {
  address?: string;
  timezone?: string;
  latitude?: number;
  longitude?: number;
}

// User-facing preference for which page to land on at sign-in. Both
// pages stay reachable from the sidebar; this is only used to pick the
// post-login redirect target.
export type LandingPage = "overview" | "map";

// AuditEntry mirrors the JSON shape returned by GET /api/v1/audit.
// before/after are intentionally `unknown` — the cloud returns whatever
// row_to_json produced for the target table, and the shape varies by
// target_kind. The UI renders these as JSON, not typed objects.
export interface AuditEntry {
  id: number;
  actor: string;
  action: string;
  target_kind: string;
  target_id?: string;
  before?: unknown;
  after?: unknown;
  metadata?: Record<string, unknown>;
  ts: string;
}

export interface Telemetry {
  device_id: string;
  device_name: string;
  device_type: DeviceType;
  location?: string;
  protocol: string;
  status: DeviceStatus;
  timestamp: string;
  metrics?: Record<string, unknown>;
  lens_metrics?: Record<string, unknown>;
  tags?: Record<string, string>;
  error?: string;
}

export interface DeviceEvent {
  device_id: string;
  device_name: string;
  device_type: DeviceType;
  event_type: string;
  payload?: Record<string, unknown>;
  timestamp: string;
}

export interface CommandRequest {
  name: string;
  args?: Record<string, unknown>;
}

export interface CommandResponse {
  raw: string;
  parsed?: Record<string, unknown>;
  latency_ms: number;
}

// CommandStatus mirrors commands.Status in the cloud queue package.
// "Terminal" states (succeeded / failed / cancelled) stop polling.
export type CommandStatus =
  | "pending"
  | "in_progress"
  | "succeeded"
  | "failed"
  | "cancelled";

// Command row as returned by GET /api/v1/commands/{id}. Used by the
// portal's poll-until-terminal path when the initial dispatch returns
// 202 because the device is taking longer than the cloud's synchronous
// wait ceiling.
export interface Command {
  id: string;
  device_id: string;
  reported_id: string;
  name: string;
  args?: Record<string, unknown>;
  status: CommandStatus;
  result?: CommandResponse;
  error?: string;
  submitted_at: string;
  claimed_at?: string;
  completed_at?: string;
}

export interface FleetStatus {
  total: number;
  online: number;
  offline: number;
  unknown: number;
  switched_off?: number; // switched off for the night by Room Readiness
  time: string;
}

export type AlertSeverity = "info" | "warning" | "critical";
export type AlertStatus = "open" | "acknowledged" | "resolved";

export interface AlertItem {
  id: string;
  // What the alert is about: a device, a Collector, or a room (a failed
  // Room Readiness health check or power cycle).
  subject_kind?: "device" | "collector" | "room";
  device_id: string;
  device_name: string;
  collector_id?: string;
  collector_name?: string;
  room_id?: string;
  room_name?: string;
  alert_key: string;
  severity: AlertSeverity;
  message: string;
  payload?: unknown;
  status: AlertStatus;
  opened_at: string;
  acknowledged_at?: string;
  acknowledged_by?: string;
  resolved_at?: string;
  resolved_by?: string;
}

// alertSubject names what an alert is about and where to look at it. Room
// alerts open the failed run (its id is in the payload).
export function alertSubject(a: AlertItem): { name: string; href: string } {
  if (a.subject_kind === "collector") {
    return { name: a.collector_name || "Collector", href: "/collectors" };
  }
  if (a.subject_kind === "room") {
    const runId = (a.payload as { run_id?: string } | undefined)?.run_id;
    return {
      name: a.room_name || "Room",
      href: runId ? `/nightly/runs/${encodeURIComponent(runId)}` : "/nightly/runs",
    };
  }
  return { name: a.device_name, href: `/devices/${encodeURIComponent(a.device_id)}` };
}

export interface AlertsSummary {
  open: number;
  acknowledged: number;
  critical_open: number;
}

export type NotificationChannelType = "email" | "teams" | "webhook" | "servicenow";

// Non-secret ServiceNow settings as returned by the API. The password is
// write-only: send it in config.password, read back has_password.
export interface ServiceNowChannelConfig {
  username?: string;
  assignment_group?: string;
  caller?: string;
  category?: string;
  subcategory?: string;
  close_code?: string;
  resolved_state?: string;
  has_password?: boolean;
}

export interface NotificationChannel {
  id: string;
  name: string;
  type: NotificationChannelType;
  target: string;
  min_severity: AlertSeverity;
  enabled: boolean;
  last_sent_at?: string;
  last_error?: string;
  config?: ServiceNowChannelConfig; // servicenow channels only
}

export interface NotificationChannelBody {
  name: string;
  type?: NotificationChannelType; // omit on PATCH (type is immutable)
  target: string;
  min_severity: AlertSeverity;
  enabled?: boolean;
  config?: Record<string, string>; // omit to keep the stored config
}

export interface DeviceUptimeRow {
  device_id: string;
  name: string;
  location: string;
  samples: number;
  online_samples: number;
  uptime_pct?: number;
  current_status: DeviceStatus;
  last_seen_at?: string;
}

// Device events report: events per room, split into alerts and device
// messages. A high count means a noisy or faulty device, not a busy room.
export interface DeviceEventsRow {
  room_id: string;
  room_name: string;
  building_name: string;
  device_count: number;
  event_count: number;
  alert_count: number;
  message_count: number;
  last_event_at?: string;
}

// WarrantyBucket mirrors the backend's warrantyBucket() classifier in
// portalapi/reports.go — the enum values are used to pick a chip colour.
export type WarrantyBucket =
  | "expired"
  | "lt_30d"
  | "lt_90d"
  | "lt_365d"
  | "later"
  | "no_date";

export interface WarrantyRow {
  asset_id: string;
  asset_tag?: string;
  name: string;
  category: string;
  manufacturer?: string;
  model?: string;
  serial_number?: string;
  status: string;
  location?: string;
  warranty_end?: string;
  days_remaining?: number;
  bucket: WarrantyBucket;
}

// Room usage report: hours with a call or people in the room, from device
// readings. has_usage_signal is false when no device in the room reports
// calls or people, so its hours mean "no data", not "idle".
export interface RoomUsageRow {
  room_id: string;
  room_name: string;
  building_name: string;
  device_count: number;
  has_usage_signal: boolean;
  hours_in_use: number;
  hours_in_calls: number;
  hours_occupied: number;
  days_in_use: number;
  avg_hours_per_day: number;
  peak_people: number | null;
  display_on_hours: number;
}

export interface PowerRow {
  room_id: string;
  room_name: string;
  building_name: string;
  rated_devices: number;
  unrated_devices: number;
  consumed_kwh: number;
  saved_kwh: number;
  nightly_runs: number;
  avg_off_hours: number;
}

export interface FirmwareRow {
  device_id: string;
  name: string;
  location: string;
  make?: string;
  model?: string;
  firmware_version?: string;
  // Per-(make, model) reference data — populated from firmware_targets when
  // an admin has curated one. Empty when no target is set; the UI falls back
  // to a neutral fleet breakdown per model group.
  target_version?: string;
  docs_url?: string;
}

export interface FirmwareTarget {
  id: string;
  make: string;
  model: string;
  target_version?: string;
  docs_url?: string;
  notes?: string;
  updated_at?: string;
  updated_by?: string;
}

export interface FirmwareTargetBody {
  make: string;
  model: string;
  target_version?: string;
  docs_url?: string;
  notes?: string;
}

export interface BulkCommandResult {
  device_id: string;
  command_id?: string;
  error?: string;
}

export interface BulkCommandResponse {
  results: BulkCommandResult[];
}

// UserRow — a tenant user. role is legacy (a "primary role" name the
// backend derives from the highest-privilege system-default role the
// user holds; falls back to the first custom role's name). role_ids +
// role_names are the authoritative multi-role assignment.
// Physical scope: one id list per hierarchy level (business unit, region,
// location, building, room). The user sees everything under ANY listed
// node; all empty = the whole tenant. Enforced by database row-level
// security (cloud migration 0047). The region/location/room lists are
// optional so an older API that doesn't send them still renders.
export interface UserRow {
  id: string;
  email: string;
  full_name?: string;
  role: string; // legacy primary-role display name
  role_ids: string[];
  role_names: string[];
  // Roles that come from Entra group mappings: rebuilt at every Microsoft
  // sign-in, so unticking one only lasts until the user next signs in.
  entra_role_ids?: string[];
  building_scope_ids: string[];
  // business_unit_scope_ids: empty = unscoped at BU level. Only ever
  // populated when the tenant has business_units_enabled; the backend
  // rejects writes that set this while the flag is off.
  business_unit_scope_ids: string[];
  region_scope_ids?: string[];
  location_scope_ids?: string[];
  room_scope_ids?: string[];
  disabled: boolean;
  created_at?: string;
  last_login_at?: string;
}

// CreateUserBody — role_ids is required and must be non-empty. Password
// is required on create only; reset flow is separate. building_scope_ids
// empty/omitted = unscoped (full tenant). business_unit_scope_ids has the
// same "empty = unscoped" semantics, orthogonal to building scope.
export interface CreateUserBody {
  email: string;
  // Optional when send_invite is set: the user chooses their own.
  password?: string;
  // Email the user a link to set their password (valid 7 days).
  send_invite?: boolean;
  full_name?: string;
  role_ids: string[];
  building_scope_ids?: string[];
  business_unit_scope_ids?: string[];
  region_scope_ids?: string[];
  location_scope_ids?: string[];
  room_scope_ids?: string[];
}

// UpdateUserBody — every field optional; PATCH semantics on the cloud
// touch only the columns whose value is provided. role_ids replaces the
// user's full role assignment set (a set is a set). building_scope_ids
// replaces the scope wholesale — pass [] to clear.
export interface UpdateUserBody {
  full_name?: string;
  role_ids?: string[];
  building_scope_ids?: string[];
  business_unit_scope_ids?: string[];
  region_scope_ids?: string[];
  location_scope_ids?: string[];
  room_scope_ids?: string[];
  disabled?: boolean;
}

// CreateCustomerBody — vendor-only helpdesk call. initial_admin is
// optional but strongly recommended; without it the new tenant has no
// way for anyone to log in until a second call creates a user.
export interface CreateCustomerBody {
  name: string;
  entra_tenant_id?: string;
  // URL slug for <slug>.<env>.involvecloud.com sign-in. Server enforces the
  // same `[a-z0-9-]{3,50}` shape as customers_slug_format + rejects reserved
  // names (app, api, helpdesk, ...).
  slug?: string;
  initial_admin?: {
    email: string;
    password: string;
    full_name?: string;
  };
}

// PATCH /api/v1/helpdesk/customers/{id}. Pointer-style semantics on the
// wire: absent field means "no change"; explicit empty string on slug
// clears it to NULL. Name cannot be blank.
export interface UpdateCustomerBody {
  name?: string;
  slug?: string;
}

export interface CreateCustomerResponse {
  customer_id: string;
  region_id: string;
  location_id: string;
  building_id: string;
  room_id: string;
  admin_user_id: string;
}

// Role catalogue — per-tenant. System defaults have is_system_default=true
// and reject writes at the backend. Permissions are strings drawn from the
// catalogue in lib/permissions.ts; the backend validates against its Go
// mirror and rejects unknown keys.
export interface RoleRow {
  id: string;
  name: string;
  description?: string;
  is_system_default: boolean;
  permissions: string[];
  assigned_users: number;
  created_at?: string;
}

export interface CreateRoleBody {
  name: string;
  description?: string;
  permissions: string[];
}

// UpdateRoleBody — PATCH semantics. Passing `permissions` REPLACES the
// role's full permission set (a set is a set — additive edits get confusing
// when the client isn't sure of the current state).
export interface UpdateRoleBody {
  name?: string;
  description?: string;
  permissions?: string[];
}

// Public API tokens. Wire shape mirrors the Go apiTokenRow in portalapi.
// The raw `token` secret is ONLY returned by createAPIToken — the list
// endpoint never surfaces it, and the DB never stores it in plaintext.
// token_prefix is safe to display: it's the first 8 hex chars of the
// wire token, useful as a stable label the operator can compare against
// what's configured in the integrating system.
export interface APITokenRow {
  id: string;
  name: string;
  token_prefix: string;
  scopes: string[];
  created_at: string;
  created_by?: string;
  last_used_at?: string | null;
  last_used_ip?: string;
  expires_at?: string | null;
  revoked_at?: string | null;
  revoked_by?: string;
}

export interface CreateAPITokenBody {
  name: string;
  scopes: string[];
  expires_at?: string | null;
}

export interface CreateAPITokenResponse extends APITokenRow {
  // Raw wire token — shown to the operator exactly once and then
  // discarded. Format: avb_<prefix>_<secret>.
  token: string;
}

// Entra group -> role mapping (M3). Same wire shape for both customer +
// vendor scopes; role_id is only populated for customer mappings when
// the role name still resolves (empty on orphaned mappings + all vendor
// rows, since the vendor path has no roles table).
export interface RoleMappingRow {
  id: string;
  group_id: string;
  role: string;
  role_id?: string;
  created_at?: string;
}

export interface CreateRoleMappingBody {
  group_id: string;
  role: string;
}

export interface UpdateRoleMappingBody {
  role: string;
}

// Vendor-tenant user row (M3.1). Slimmer than the customer UserRow — no
// role_ids / role_names / building scope, and role_source is exposed so
// admins can see at-a-glance whether a role is Entra-managed or a
// manual override.
export interface VendorUserRow {
  id: string;
  email: string;
  full_name?: string;
  role: string;         // admin | operator | viewer
  role_source: string;  // 'entra' | 'manual'
  provider: string;     // 'local' | 'entra'
  disabled: boolean;
  roadmap_editor?: boolean;
  created_at?: string;
  last_login_at?: string;
}

export interface UpdateVendorUserBody {
  full_name?: string;
  role?: string;
  disabled?: boolean;
  roadmap_editor?: boolean;
}

export interface HealthResponse {
  status: string;
  time: string;
}

// AdapterInfo mirrors av-bridge-cloud/internal/adapters/catalogue.go — the
// single source of truth for which protocols exist and what each does.
// Powered by GET /api/v1/adapters. device_count is populated per-request
// from a COUNT(*) over the tenant's devices table (RLS enforces scope).
export type AdapterKind = "vendor" | "transport" | "probe";

export interface AdapterConfigField {
  name: string;
  required: boolean;
  description: string;
  example?: string;
}

export interface AdapterInfo {
  id: string;
  name: string;
  vendor?: string;
  kind: AdapterKind;
  description: string;
  device_types: string[];
  power: { on: boolean; off: boolean };
  commands?: string[];
  metrics?: string[];
  dynamic_commands?: boolean;
  config_schema: AdapterConfigField[];
  example_config: string;
  docs_url?: string;
  device_count: number;
  // In the customer's adapter library. Customers are only sent enabled
  // adapters; Involve users get every adapter with this flag. Absent from
  // an older cloud, which means enabled.
  enabled?: boolean;
}

// Adapter library: a customer's enabled adapters (GET /api/v1/adapter-library).
// Only Involve users (can_manage) may switch them on or off.
export interface AdapterLibraryItem {
  id: string;
  name: string;
  vendor?: string;
  kind: AdapterKind | "integration";
  description: string;
  device_types: string[];
  enabled: boolean;
  in_use: number;
  connected?: boolean;
  enabled_at?: string;
  enabled_by?: string;
}

export interface AdapterLibrary {
  can_manage: boolean;
  items: AdapterLibraryItem[];
}

// isAdapterEnabled: absent (older cloud) counts as enabled.
export function isAdapterEnabled(a: { enabled?: boolean }): boolean {
  return a.enabled !== false;
}

// Product roadmap (Involve's own plans). Mirrors cloud internal/roadmap.
export type RoadmapStatus = "committed" | "planned" | "exploring";

export interface RoadmapSettings {
  title: string;
  headline: string;
  lede: string;
  disclaimer: string;
  as_of: string; // YYYY-MM-DD
  updated_at: string;
}

export interface RoadmapPeriod {
  id: string;
  position: number;
  name: string;
  months: string;
  is_current: boolean;
}

export interface RoadmapTheme {
  id: string;
  position: number;
  name: string;
  note: string;
}

export interface RoadmapItem {
  id: string;
  theme_id: string;
  period: number;
  status: RoadmapStatus;
  release_month?: string;
  title: string;
  description: string;
  position: number;
}

export interface RoadmapShipped {
  id: string;
  when: string;
  title: string;
  position: number;
}

export interface Roadmap {
  settings: RoadmapSettings;
  periods: RoadmapPeriod[];
  themes: RoadmapTheme[];
  items: RoadmapItem[];
  shipped: RoadmapShipped[];
}

export interface SharedRoadmap extends Roadmap {
  shared_with: string;
}

// Roadmap editor (helpdesk). Bodies mirror cloud internal/roadmap inputs.
export interface RoadmapItemBody {
  theme_id?: string;
  period?: number;
  status?: RoadmapStatus;
  release_month?: string;
  title?: string;
  description?: string;
}

export interface RoadmapLink {
  id: string;
  name: string;
  expires_at: string;
  created_by: string;
  created_at: string;
  last_used_at: string | null;
  use_count: number;
  revoked_at: string | null;
}

export interface RoadmapNewLink {
  link: RoadmapLink;
  url: string;
}

// ---- Integrations (Poly Lens etc.) ----

export type IntegrationProvider = "poly_lens" | "neat_pulse" | "logitech_sync" | "microsoft_365" | "servicenow";
export type IntegrationStatus =
  | "connected"
  | "disconnected"
  | "error"
  | "not_connected"
  | "coming_soon";

export interface Integration {
  provider: IntegrationProvider;
  status: IntegrationStatus;
  account_id?: string;
  account_name?: string;
  allow_tagging: boolean;
  has_secret: boolean;
  client_id?: string;
  last_success_at?: string;
  last_error?: string;
  linked_devices: number;
  // In the customer's adapter library (absent from an older cloud: enabled).
  enabled?: boolean;
}

export interface LensAccount {
  id: string;
  name: string;
}

export interface LensCredentials {
  client_id: string;
  client_secret?: string;
}

export interface LensSaveBody extends LensCredentials {
  account_id: string;
  allow_tagging: boolean;
}

export interface LensDevice {
  external_id: string;
  name: string;
  model: string;
  serial: string;
  mac: string;
  room_name: string;
  site_name: string;
  connected: boolean;
  linked_device_id?: string;
  already_monitored_as?: string;
  already_monitored_device_id?: string;
}

export interface LensDevicesResult {
  devices: LensDevice[];
  degraded?: boolean;
}

// Neat Pulse: the organisation id is the integration's account_id.
export interface NeatCredentials {
  org_id: string;
  api_key?: string;
}

export interface NeatTestResult {
  org_id: string;
  device_count: number;
}

// One room main unit in the Neat Pulse picker (paired Pads are left out).
export interface NeatDevice {
  external_id: string;
  name: string;
  model: string;
  serial: string;
  room_name: string;
  location_name: string;
  region_name: string;
  connected: boolean;
  primary_mode: string;
  // teams_room / zoom_room from the primary mode; "" when Pulse doesn't say.
  suggested_type: "" | "teams_room" | "zoom_room";
  linked_device_id?: string;
  already_monitored_as?: string;
  already_monitored_device_id?: string;
}

export interface NeatDevicesResult {
  devices: NeatDevice[];
}
