"use client";

import { useEffect, useState } from "react";
import { Loader2 } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  CommandEditor,
  commandsFromRows,
  rowsFromCommands,
  type CommandRow,
} from "@/components/command-editor";
import {
  SubscriptionEditor,
  rowsFromSubscriptions,
  subscriptionsFromRows,
  type SubscriptionRow,
} from "@/components/subscription-editor";
import { TeamsRoomForm } from "@/components/teams-room-form";
import { TagEditor, rowsFromTags, tagsFromRows, type TagRow } from "@/components/tag-editor";
import { api, MoveError } from "@/lib/api";
import type {
  AdapterInfo,
  AssetRow,
  CollectorSummary,
  CreateDeviceBody,
  DeviceAssetInput,
  DeviceDetail,
  NamedRow,
  Subscription,
  UpdateDeviceBody,
} from "@/lib/types";
import { DEVICE_TYPE_LABELS, DEVICE_TYPES, isAdapterEnabled, isCloudSource } from "@/lib/types";

const TYPES = DEVICE_TYPES;

// Human-readable labels for the adapter-kind optgroups in the protocol
// picker. Order here is display order in the dropdown — vendor integrations
// first (what people want), transports as generic escape hatches, probes last.
const KIND_LABELS: Record<AdapterInfo["kind"], string> = {
  vendor: "Vendor integrations",
  transport: "Generic transports",
  probe: "Probes",
};
const KIND_ORDER: AdapterInfo["kind"][] = ["vendor", "transport", "probe"];

interface DeviceFormProps {
  mode: "create" | "edit";
  // edit-mode: pre-filled current values (creds excluded from the API).
  initial?: DeviceDetail;
  // create-mode "monitor this asset" pre-fill. When supplied, seeds the
  // form with the asset's room + name and marks the linked asset_id so
  // the created device is bound to this CMDB row on save. Used by the
  // /assets page's "Set up monitoring" action.
  assetToLink?: AssetRow;
  onCancel: () => void;
  // On success the parent decides what to do (close + refresh, navigate, etc).
  // It receives the device id so the parent can navigate to it on create.
  onSuccess: (deviceId: string) => void;
}

// Internal shape — all strings/numbers so the inputs can bind directly. JSON
// fields are kept as their stringified form in textareas; we parse on submit.
interface FormState {
  collector_id: string;
  reported_id: string;
  name: string;
  type: string;
  protocol: string;
  address: string;
  baud_rate: string;
  username: string;
  password: string;
  poll_rate_seconds: string;
  power_watts_on: string;
  power_watts_standby: string;
  room_id: string;
  asset_id: string;
  // Physical inventory section — populated from initial.asset on edit,
  // then either PATCHed (asset_id set) or turned into a new asset row
  // (asset_id empty + any field filled) on submit.
  asset_tag: string;
  asset_category: string;
  asset_manufacturer: string;
  asset_model: string;
  asset_serial: string;
  asset_status: string;
  asset_purchase_date: string;
  asset_warranty_end: string;
  asset_notes: string;
  commands: CommandRow[];
  tags: TagRow[];
  subscriptions: SubscriptionRow[];
}

function emptyForm(): FormState {
  return {
    collector_id: "",
    reported_id: "",
    name: "",
    type: "",
    protocol: "",
    address: "",
    baud_rate: "",
    username: "",
    password: "",
    // Blank = the adapter's own default (60s for most devices, 5 minutes
    // for ATEN PDUs, which log in for every reading).
    poll_rate_seconds: "",
    power_watts_on: "",
    power_watts_standby: "",
    room_id: "",
    asset_id: "",
    asset_tag: "",
    asset_category: "",
    asset_manufacturer: "",
    asset_model: "",
    asset_serial: "",
    asset_status: "",
    asset_purchase_date: "",
    asset_warranty_end: "",
    asset_notes: "",
    commands: [],
    tags: [],
    subscriptions: [],
  };
}

function formFromDetail(d: DeviceDetail): FormState {
  return {
    collector_id: d.collector_id ?? "",
    reported_id: d.reported_id,
    name: d.name ?? "",
    type: d.type ?? "",
    protocol: d.protocol ?? "",
    address: d.address ?? "",
    baud_rate: d.baud_rate ? String(d.baud_rate) : "",
    username: "",
    password: "",
    poll_rate_seconds: d.poll_rate_seconds ? String(d.poll_rate_seconds) : "",
    power_watts_on: d.power_watts_on != null ? String(d.power_watts_on) : "",
    power_watts_standby: d.power_watts_standby != null ? String(d.power_watts_standby) : "",
    room_id: d.room_id ?? "",
    asset_id: d.asset_id ?? "",
    asset_tag: d.asset?.asset_tag ?? "",
    asset_category: d.asset?.category ?? "",
    asset_manufacturer: d.asset?.manufacturer ?? "",
    asset_model: d.asset?.model ?? "",
    asset_serial: d.asset?.serial_number ?? "",
    asset_status: d.asset?.status ?? "",
    asset_purchase_date: d.asset?.purchase_date ?? "",
    asset_warranty_end: d.asset?.warranty_end ?? "",
    asset_notes: d.asset?.notes ?? "",
    commands: rowsFromCommands(d.commands),
    tags: rowsFromTags(d.tags),
    subscriptions: rowsFromSubscriptions(d.subscriptions),
  };
}

// buildAssetPayload returns a DeviceAssetInput built from the form's
// Physical inventory fields — or undefined when nothing is populated, so
// the backend leaves any existing asset alone. Empty-string fields are
// dropped rather than sent; the backend treats unpopulated fields as
// "don't touch" (patch semantics) on the linked-asset path.
function buildAssetPayload(form: FormState): DeviceAssetInput | undefined {
  const payload: DeviceAssetInput = {};
  if (form.asset_tag) payload.asset_tag = form.asset_tag;
  if (form.asset_category) payload.category = form.asset_category;
  if (form.asset_manufacturer) payload.manufacturer = form.asset_manufacturer;
  if (form.asset_model) payload.model = form.asset_model;
  if (form.asset_serial) payload.serial_number = form.asset_serial;
  if (form.asset_status) payload.status = form.asset_status;
  if (form.asset_purchase_date) payload.purchase_date = form.asset_purchase_date;
  if (form.asset_warranty_end) payload.warranty_end = form.asset_warranty_end;
  if (form.asset_notes) payload.notes = form.asset_notes;
  return Object.keys(payload).length > 0 ? payload : undefined;
}

// protocolToManufacturer covers the case where an adapter doesn't emit a
// manufacturer tag but the protocol implies one (Sony Bravia doesn't write
// `make` — its `product` tag is a product-line like "BRAVIA"). Reads
// straight from the adapter catalogue so a new vendor auto-populates
// here as soon as its cloud entry lands, no separate map to maintain.
function protocolToManufacturer(
  adapters: AdapterInfo[],
  protocol?: string
): string {
  if (!protocol) return "";
  const a = adapters.find((x) => x.id === protocol);
  return a?.vendor ?? "";
}

// deviceTypeToAssetCategory mirrors the backend helper in
// portalapi/admin_handlers.go so the pull can also seed the category
// picker when the operator hasn't chosen one.
function deviceTypeToAssetCategory(deviceType?: string): string {
  switch (deviceType) {
    case "display":
      return "display";
    case "camera":
      return "camera";
    case "audio":
      return "audio";
    case "conferencing":
      return "conferencing";
    case "projector":
      return "projector";
    case "touch_panel":
      return "touch_panel";
    default:
      return "";
  }
}

// pullFromDeviceTags reads the discovery tags each adapter writes on
// connect (see internal/device/adapters/*.go on the bridge) and maps them
// onto the asset fields. Cross-adapter mapping:
//
//   manufacturer  ← tags.make || tags.manufacturer  (Poly, others)
//                   → falls back to a value derived from device.protocol
//                     so Sony/Aurora/Biamp get a sensible default.
//   model         ← tags.model || tags.machine_type (Aurora fallback)
//   serial        ← tags.serial || tags.serial_number
//   category      ← device.type mapped through the same table the backend
//                   uses (only offered when the operator hasn't picked
//                   a category yet — non-destructive).
//   notes         ← firmware, firmware_date, mac_address, hostname,
//                   generation, api_version — one line per, appended to
//                   whatever notes already exist without duplicating.
//
// Returns only fields for which we have a value; the caller merges into
// the existing form state so untouched fields keep the operator's input.
// asString safely coerces a metrics-map value (unknown from the wire) to
// a non-empty string, or returns "" for anything else. Metrics come in
// as jsonb — most inventory values are strings but a few adapters emit
// numbers (uptime seconds, etc.) that we don't want to treat as inventory.
function asString(v: unknown): string {
  if (typeof v === "string") return v.trim();
  return "";
}

function pullFromDeviceTags(
  adapters: AdapterInfo[],
  tags: Record<string, string> | undefined,
  protocol?: string,
  deviceType?: string,
  metrics?: Record<string, unknown>,
  lensMetrics?: Record<string, unknown>
): {
  manufacturer?: string;
  model?: string;
  serial?: string;
  category?: string;
  notes?: string[];
} {
  const t = tags ?? {};
  const m = metrics ?? {};
  const lm = lensMetrics ?? {};
  const out: {
    manufacturer?: string;
    model?: string;
    serial?: string;
    category?: string;
    notes?: string[];
  } = {};

  // Manufacturer: prefer explicit adapter tags, then Lens (Poly cloud)
  // manufacturer if available, then the protocol map. Sony's `product`
  // tag ("BRAVIA") is a product line, so it's skipped here.
  let manufacturer = t.make || t.manufacturer || asString(lm.manufacturer);
  if (!manufacturer) manufacturer = protocolToManufacturer(adapters, protocol);
  if (manufacturer) out.manufacturer = manufacturer;

  // Model: tag first, then Aurora's machine_type, then Lens hardware
  // fields (Poly Studio X70 → hardware_model "PolyStudio-X70").
  const model =
    t.model ||
    t.machine_type ||
    asString(lm.hardware_model) ||
    asString(lm.hardware_product);
  if (model) out.model = model;

  // Serial: tag first, then telemetry metrics. Poly puts serialNumber
  // in metrics under `serial_number`, not tags — this is the whole
  // reason we plumb metrics through here.
  const serial =
    t.serial ||
    t.serial_number ||
    asString(m.serial_number) ||
    asString(m.serial);
  if (serial) out.serial = serial;

  const category = deviceTypeToAssetCategory(deviceType);
  if (category) out.category = category;

  const notes: string[] = [];
  // Firmware: tag (Sony/Aurora) OR metric software_version (Poly).
  const firmware =
    t.firmware_version || asString(m.software_version) || asString(m.firmware_version);
  if (firmware) notes.push(`Firmware: ${firmware}`);
  if (t.firmware_date) notes.push(`Firmware date: ${t.firmware_date}`);
  // MAC: tag (Sony/Aurora), metric (rare), or Lens (Poly cloud).
  const mac = t.mac_address || asString(m.mac_address) || asString(lm.mac_address);
  if (mac) notes.push(`MAC: ${mac}`);
  // IP: metric (Poly puts it here) or tag (Aurora).
  const ip = t.ip_address || asString(m.ip_address);
  if (ip) notes.push(`IP: ${ip}`);
  if (t.hostname) notes.push(`Hostname: ${t.hostname}`);
  if (t.generation) notes.push(`Generation: ${t.generation}`);
  if (t.api_version) notes.push(`API: ${t.api_version}`);
  const room = asString(lm.room);
  if (room) notes.push(`Lens room: ${room}`);
  if (notes.length > 0) out.notes = notes;

  return out;
}

// mergeNotes appends new lines to an existing notes string, replacing any
// prior line with the same "Key:" prefix (so pulling twice after a
// firmware upgrade doesn't leave two "Firmware:" lines) and de-duplicating
// exact matches. Preserves any operator-written prose in the notes.
function mergeNotes(existing: string, incoming: string[]): string {
  if (incoming.length === 0) return existing;
  const incomingKeys = new Set(
    incoming
      .map((line) => line.match(/^([^:]+):/)?.[1]?.trim())
      .filter((k): k is string => !!k)
  );
  const existingLines = existing ? existing.split(/\r?\n/) : [];
  const kept = existingLines.filter((line) => {
    const key = line.match(/^([^:]+):/)?.[1]?.trim();
    if (key && incomingKeys.has(key)) return false; // will be replaced
    return true;
  });
  return [...kept, ...incoming].join("\n").trim();
}

// suggestProtocolFromManufacturer maps a manufacturer name to the bridge
// adapter most likely to work. Used by the "Set up monitoring" flow from
// the /assets page so the operator doesn't stare at an empty protocol
// picker. Case-insensitive prefix match against the vendor field of every
// vendor-kind adapter in the catalogue, so new vendors auto-suggest as
// soon as they land. Returns "" when nothing obvious matches; the form's
// default (no selection) then applies.
//
// Legacy alias handling: "Polycom" strings still route to poly_videoos
// even though the vendor field says "HP / Poly" — Polycom-branded gear
// predates the HP acquisition and is still in service.
function suggestProtocolFromManufacturer(
  adapters: AdapterInfo[],
  mfr?: string
): string {
  if (!mfr) return "";
  const m = mfr.toLowerCase();
  for (const a of adapters) {
    if (a.kind !== "vendor" || !a.vendor) continue;
    if (m.startsWith(a.vendor.toLowerCase())) return a.id;
  }
  if (m.startsWith("polycom")) {
    return adapters.find((a) => a.id === "poly_videoos")?.id ?? "";
  }
  return "";
}

// Asset category / status labels — kept in the device form so the picker
// stays self-contained. Values match backend allowedAssetCategories /
// allowedAssetStatuses in portalapi/assets.go.
const ASSET_CATEGORIES = [
  "display", "camera", "audio", "conferencing", "control_panel",
  "touch_panel", "cable", "mount", "rack", "remote", "microphone",
  "speaker", "projector", "screen", "computer", "furniture", "storage",
  "other",
] as const;
const ASSET_STATUSES = [
  { key: "in_service", label: "In service" },
  { key: "in_storage", label: "In storage" },
  { key: "in_repair", label: "In repair" },
  { key: "retired", label: "Retired" },
] as const;

// Protocol of a Teams Room on Windows the Collector reads directly.
const MTR_PROTOCOL = "mtr_windows";
// Where the Windows Teams Rooms setup page lives, when the docs site is
// configured for this portal; otherwise the note names the page.
const DOCS_URL = process.env.NEXT_PUBLIC_DOCS_URL?.replace(/\/$/, "");

// withTag returns rows with tag `name` set to `value` (added when missing;
// removed when value is blank).
function withTag(rows: TagRow[], name: string, value: string): TagRow[] {
  const i = rows.findIndex((r) => r.name.trim() === name);
  if (!value.trim()) return i < 0 ? rows : rows.filter((_, j) => j !== i);
  if (i >= 0) return rows.map((r, j) => (j === i ? { ...r, value } : r));
  return [...rows, ...rowsFromTags({ [name]: value })];
}

const labelClass =
  "text-xs font-medium text-muted-foreground uppercase tracking-wide";
const inputClass =
  "h-9 w-full rounded-md border border-input bg-background px-3 text-sm shadow-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring";
const textareaClass =
  "w-full rounded-md border border-input bg-background px-3 py-2 text-xs font-mono shadow-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring";

export function DeviceForm({
  mode,
  initial,
  assetToLink,
  onCancel,
  onSuccess,
}: DeviceFormProps) {
  const [form, setForm] = useState<FormState>(() => {
    if (initial) return formFromDetail(initial);
    if (assetToLink) {
      // Pre-fill create-mode from an asset the user is turning into a
      // monitored device. Room + name come from the asset; the asset_id
      // is set so the newly-created device is bound to it on save.
      // Protocol is filled in a follow-up effect once /api/v1/adapters
      // has loaded — suggestProtocolFromManufacturer needs the catalogue
      // to match against and that's a network call.
      return {
        ...emptyForm(),
        name: assetToLink.name,
        room_id: assetToLink.room_id ?? "",
        asset_id: assetToLink.id,
        protocol: "",
        // Also mirror the asset fields into the inventory section so the
        // operator can tweak before creating the device. Category + status
        // come along so the auto-fill isn't destructive.
        asset_tag: assetToLink.asset_tag ?? "",
        asset_category: assetToLink.category ?? "",
        asset_manufacturer: assetToLink.manufacturer ?? "",
        asset_model: assetToLink.model ?? "",
        asset_serial: assetToLink.serial_number ?? "",
        asset_status: assetToLink.status ?? "",
        asset_purchase_date: assetToLink.purchase_date ?? "",
        asset_warranty_end: assetToLink.warranty_end ?? "",
        asset_notes: assetToLink.notes ?? "",
      };
    }
    return emptyForm();
  });
  const [collectors, setCollectors] = useState<CollectorSummary[]>([]);
  const [rooms, setRooms] = useState<NamedRow[]>([]);
  const [buildings, setBuildings] = useState<NamedRow[]>([]);
  const [assets, setAssets] = useState<AssetRow[]>([]);
  // Adapter catalogue drives the protocol picker and the pull-from-device
  // manufacturer default. Sourced from GET /api/v1/adapters (backed by
  // av-bridge-cloud/internal/adapters/catalogue.go) so adding a new
  // adapter to the cloud catalogue immediately makes it selectable here
  // without a portal code change.
  const [adapters, setAdapters] = useState<AdapterInfo[]>([]);
  // Latest telemetry for the device being edited — used by the Pull from
  // device button to reach adapters that stash inventory in metrics
  // (Poly serial_number, software_version, ip_address) rather than tags.
  const [telemetryMetrics, setTelemetryMetrics] = useState<Record<string, unknown> | undefined>(undefined);
  const [telemetryLensMetrics, setTelemetryLensMetrics] = useState<Record<string, unknown> | undefined>(undefined);
  const [loadingLookups, setLoadingLookups] = useState(true);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);
  // A Teams Room on Windows read directly by a Collector (mtr_windows) uses
  // this form rather than the Poly Lens one.
  const [teamsDirect, setTeamsDirect] = useState(
    () => !!initial && !isCloudSource(initial.source) && initial.type === "teams_room"
  );

  useEffect(() => {
    const ctrl = new AbortController();
    Promise.all([
      api.listCollectors(ctrl.signal),
      api.listRooms(ctrl.signal),
      api.listBuildings(ctrl.signal),
      // Only assets not already linked to another device (device_id null)
      // are useful for a fresh link; on edit we still need this asset's
      // own row visible, so include everything and let the dropdown filter
      // the "in use elsewhere" ones itself.
      api.listAssets({}, ctrl.signal).catch(() => [] as AssetRow[]),
      api.listAdapters(ctrl.signal).catch(() => [] as AdapterInfo[]),
    ])
      .then(([cs, rs, bs, as, ads]) => {
        if (ctrl.signal.aborted) return;
        setCollectors(cs);
        setRooms(rs);
        setBuildings(bs);
        setAssets(as);
        // Only adapters in the customer's adapter library can be chosen
        // (the cloud refuses others). A device being edited keeps its own.
        setAdapters(ads.filter((a) => isAdapterEnabled(a) || a.id === initial?.protocol));
        // Auto-select the only collector when creating, so the operator
        // doesn't have to pick from a list of one.
        if (mode === "create" && cs.length === 1 && !form.collector_id) {
          setForm((f) => ({ ...f, collector_id: cs[0].id }));
        }
        // Retro-fill the protocol suggestion for the assetToLink flow now
        // that the catalogue is available. Only writes when the field is
        // still blank — the operator's explicit choice always wins.
        if (
          mode === "create" &&
          assetToLink &&
          ads.length > 0 &&
          !form.protocol
        ) {
          const suggested = suggestProtocolFromManufacturer(
            ads,
            assetToLink.manufacturer
          );
          if (suggested) {
            setForm((f) => (f.protocol ? f : { ...f, protocol: suggested }));
          }
        }
      })
      .catch((e) => {
        if (!ctrl.signal.aborted)
          setError(`Could not load form options: ${(e as Error).message}`);
      })
      .finally(() => {
        if (!ctrl.signal.aborted) setLoadingLookups(false);
      });
    return () => ctrl.abort();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // Edit mode only — fetch the device's latest telemetry so the pull can
  // reach adapters (Poly VideoOS) that publish inventory info via metrics
  // rather than tags. Best-effort: any failure just leaves the pull with
  // only the tags to work from.
  useEffect(() => {
    if (!initial) return;
    const ctrl = new AbortController();
    api
      .getTelemetry(initial.id, ctrl.signal)
      .then((tel) => {
        if (ctrl.signal.aborted) return;
        setTelemetryMetrics(tel.metrics as Record<string, unknown> | undefined);
        setTelemetryLensMetrics(
          tel.lens_metrics as Record<string, unknown> | undefined
        );
      })
      .catch(() => {
        /* device may not have telemetry yet; the pull just skips metrics */
      });
    return () => ctrl.abort();
  }, [initial]);

  const set = <K extends keyof FormState>(k: K, v: FormState[K]) =>
    setForm((f) => ({ ...f, [k]: v }));

  const isEdit = mode === "edit";
  // The Collector form is showing a Teams Room on Windows (Direct).
  const mtr = teamsDirect && form.type === "teams_room";

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    setError(null);

    let commands: Record<string, string> | undefined;
    let tags: Record<string, string> | undefined;
    let subscriptions: Subscription[] | undefined;
    try {
      commands = commandsFromRows(form.commands);
      tags = tagsFromRows(form.tags);
      subscriptions = subscriptionsFromRows(form.subscriptions);
    } catch (e) {
      setError((e as Error).message);
      return;
    }

    // Build the inline asset sub-object from the Physical inventory
    // section — omitted entirely when no field is populated so the
    // backend leaves any existing asset alone.
    const assetInline = buildAssetPayload(form);

    setSubmitting(true);
    try {
      if (mode === "create") {
        if (!form.collector_id || !form.reported_id) {
          throw new Error("collector and reported_id are required");
        }
        const body: CreateDeviceBody = {
          collector_id: form.collector_id,
          reported_id: form.reported_id,
          name: form.name || undefined,
          type: form.type || undefined,
          protocol: form.protocol || undefined,
          address: form.address || undefined,
          baud_rate: form.baud_rate ? Number(form.baud_rate) : undefined,
          username: form.username || undefined,
          password: form.password || undefined,
          poll_rate_seconds: form.poll_rate_seconds
            ? Number(form.poll_rate_seconds)
            : undefined,
          power_watts_on: form.power_watts_on
            ? Number(form.power_watts_on)
            : undefined,
          power_watts_standby: form.power_watts_standby
            ? Number(form.power_watts_standby)
            : undefined,
          room_id: form.room_id || undefined,
          asset_id: form.asset_id || undefined,
          asset: assetInline,
          commands,
          tags,
          subscriptions,
          platform: mtr ? "windows" : undefined,
        };
        const { id } = await api.createDevice(body);
        onSuccess(id);
      } else {
        // Edit: send everything; the cloud's PATCH treats supplied fields as
        // the new value (empty string clears). Username/password only sent
        // when the operator typed something — otherwise the existing values
        // stay put.
        const body: UpdateDeviceBody = {
          name: form.name,
          type: form.type || "",
          protocol: form.protocol || "",
          address: form.address,
          baud_rate: form.baud_rate ? Number(form.baud_rate) : 0,
          poll_rate_seconds: form.poll_rate_seconds
            ? Number(form.poll_rate_seconds)
            : 0,
          power_watts_on: form.power_watts_on
            ? Number(form.power_watts_on)
            : undefined,
          power_watts_standby: form.power_watts_standby
            ? Number(form.power_watts_standby)
            : undefined,
          room_id: form.room_id,
          asset_id: form.asset_id,
          asset: assetInline,
          commands: commands ?? {},
          tags: tags ?? {},
          subscriptions: subscriptions ?? [],
        };
        if (form.username) body.username = form.username;
        if (form.password) body.password = form.password;
        if (!initial) throw new Error("missing initial device for edit");
        // A collector change is a move, which has its own endpoint (it
        // also hands the device's pending commands over and tells both
        // bridges to re-pull). Do it first so a clash on the target
        // collector stops the save before anything else changes.
        if (form.collector_id && form.collector_id !== initial.collector_id) {
          try {
            await api.moveDevices([initial.id], form.collector_id);
          } catch (e) {
            if (e instanceof MoveError && e.conflicts.length > 0) {
              throw new Error(
                `The chosen collector already has a device with reported ID "${form.reported_id}". Nothing was saved.`
              );
            }
            throw e;
          }
        }
        await api.updateDevice(initial.id, body);
        onSuccess(initial.id);
      }
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setSubmitting(false);
    }
  };

  // Teams Rooms and Zoom Rooms read from a vendor cloud (Poly Lens, Neat
  // Pulse) get their own form (no Collector, protocol, address or
  // credentials). A Windows Teams Room read directly by a Collector
  // ("Direct") uses the form below with type and protocol fixed.
  if (
    (!isEdit && ((form.type === "teams_room" && !teamsDirect) || form.type === "zoom_room")) ||
    (isEdit && isCloudSource(initial?.source))
  ) {
    return (
      <TeamsRoomForm
        mode={mode}
        roomType={form.type === "zoom_room" ? "zoom_room" : "teams_room"}
        initial={initial}
        rooms={rooms}
        buildings={buildings}
        loadingLookups={loadingLookups}
        onCancel={onCancel}
        onSuccess={onSuccess}
        onDirect={() => {
          setTeamsDirect(true);
          setForm((f) => ({
            ...f,
            type: "teams_room",
            protocol: MTR_PROTOCOL,
            // WinRM over HTTPS; the setup script gives the PC a self-signed
            // certificate, so accept it (the link stays encrypted).
            tags: withTag(withTag(f.tags, "winrm_https", "true"), "tls_skip_verify", "true"),
          }));
        }}
        typeSelect={
          <div>
            <label className={labelClass} htmlFor="dev-type">Type</label>
            <select
              id="dev-type"
              className={inputClass}
              value={form.type}
              onChange={(e) => set("type", e.target.value)}
            >
              <option value="">— Select —</option>
              {TYPES.map((t) => (
                <option key={t} value={t}>
                  {DEVICE_TYPE_LABELS[t]}
                </option>
              ))}
            </select>
          </div>
        }
      />
    );
  }

  const portTag = form.tags.find((r) => r.name.trim() === "port")?.value ?? "";

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      {error && (
        <div className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-sm [color:hsl(var(--destructive))]">
          {error}
        </div>
      )}

      {mtr && (
        <div className="rounded-md border bg-muted/30 p-3 text-sm">
          <div className="flex items-center gap-2">
            <span className="font-semibold">Microsoft Teams Room on Windows</span>
            <span className="text-xs text-muted-foreground">· Direct (Windows remote management)</span>
            {!isEdit && (
              <button
                type="button"
                className="ml-auto text-xs underline underline-offset-2 text-muted-foreground hover:text-foreground"
                onClick={() => {
                  setTeamsDirect(false);
                  setForm((f) => ({ ...f, protocol: "" }));
                }}
              >
                Change
              </button>
            )}
          </div>
          <p className="mt-1 text-xs text-muted-foreground">
            The Collector reads the room PC over WinRM (HTTPS, port 5986) with a local account,
            read-only. Run the setup script on the PC first:{" "}
            {DOCS_URL ? (
              <a
                className="underline underline-offset-2"
                href={`${DOCS_URL}/portal/teams-rooms-windows`}
                target="_blank"
                rel="noreferrer"
              >
                Windows Teams Rooms setup
              </a>
            ) : (
              <>see &ldquo;Windows Teams Rooms setup&rdquo; in the M.A.R.C.U.S. documentation</>
            )}
            .
          </p>
        </div>
      )}

      <div className="grid gap-3 sm:grid-cols-2">
        <div>
          <label className={labelClass}>Collector</label>
          <select
            className={inputClass}
            value={form.collector_id}
            onChange={(e) => set("collector_id", e.target.value)}
            disabled={loadingLookups}
            required
          >
            <option value="">— Select —</option>
            {collectors
              // A standby serves its primary's devices; devices are
              // always attached to the primary.
              .filter((c) => !c.standby_for)
              .map((c) => (
                <option key={c.id} value={c.id}>
                  {c.name} ({c.bridge_collector_id})
                </option>
              ))}
          </select>
          {isEdit && initial && form.collector_id !== initial.collector_id && (
            <p className="mt-1 text-xs text-muted-foreground">
              Saving moves this device to the chosen collector. Its history,
              alerts and settings move with it.
            </p>
          )}
        </div>
        <div>
          <label className={labelClass}>Reported ID</label>
          <input
            className={inputClass}
            value={form.reported_id}
            onChange={(e) => set("reported_id", e.target.value)}
            placeholder="e.g. tesira-boardroom-01"
            disabled={isEdit}
            required
          />
        </div>
        <div>
          <label className={labelClass}>Name</label>
          <input
            className={inputClass}
            value={form.name}
            onChange={(e) => set("name", e.target.value)}
            placeholder="Friendly name"
          />
        </div>
        <div>
          <label className={labelClass}>Room</label>
          <select
            className={inputClass}
            value={form.room_id}
            onChange={(e) => set("room_id", e.target.value)}
            disabled={loadingLookups}
          >
            <option value="">— Unassigned —</option>
            {rooms.map((r) => {
              const building = buildings.find((b) => b.id === r.parent_id);
              const label = building ? `${building.name} / ${r.name}` : r.name;
              return (
                <option key={r.id} value={r.id}>
                  {label}
                </option>
              );
            })}
          </select>
        </div>
        <div>
          <label className={labelClass}>Linked asset</label>
          <select
            className={inputClass}
            value={form.asset_id}
            onChange={(e) => set("asset_id", e.target.value)}
            disabled={loadingLookups}
          >
            <option value="">— No CMDB link —</option>
            {assets
              // Hide assets already linked to a different device; the current
              // device's own linked asset is always shown so the operator can
              // see + change it. Backend enforces one-device-per-asset via
              // FK semantics; this just prevents the awkward silent swap.
              .filter(
                (a) => !a.device_id || a.device_id === initial?.id
              )
              .map((a) => (
                <option key={a.id} value={a.id}>
                  {a.name}
                  {a.asset_tag ? ` (#${a.asset_tag})` : ""}
                  {a.model ? ` — ${a.model}` : ""}
                </option>
              ))}
          </select>
        </div>
        <div>
          <label className={labelClass}>Type</label>
          <select
            className={inputClass}
            value={form.type}
            onChange={(e) => set("type", e.target.value)}
            disabled={mtr}
          >
            <option value="">— Select —</option>
            {/* A Teams Room is added through the Teams Room choices (Poly
                Lens, Neat Pulse or Direct), never switched to on an existing
                device; a Zoom Room only through Neat Pulse. */}
            {TYPES.filter((t) => (!isEdit || t !== "teams_room" || mtr) && !(isEdit && t === "zoom_room")).map((t) => (
              <option key={t} value={t}>
                {DEVICE_TYPE_LABELS[t]}
              </option>
            ))}
          </select>
        </div>
        <div>
          <label className={labelClass}>Protocol</label>
          <select
            className={inputClass}
            value={form.protocol}
            onChange={(e) => set("protocol", e.target.value)}
            disabled={loadingLookups || mtr}
          >
            <option value="">— Select —</option>
            {/*
              Grouped by adapter kind so vendor integrations surface
              above the generic transports and the ping probe. If the
              device is on a protocol the catalogue no longer knows about
              (adapter removed, or the operator's on a stale portal),
              render it as an orphan option at the top so the picker
              still faithfully shows what's on the device.
            */}
            {form.protocol &&
              !adapters.some((a) => a.id === form.protocol) && (
                <option value={form.protocol}>
                  {form.protocol} (not in catalogue)
                </option>
              )}
            {KIND_ORDER.map((kind) => {
              // mtr_windows is only for Teams Rooms (chosen through Direct).
              const group = adapters.filter(
                (a) => a.kind === kind && (a.id !== MTR_PROTOCOL || mtr)
              );
              if (group.length === 0) return null;
              return (
                <optgroup key={kind} label={KIND_LABELS[kind]}>
                  {group.map((a) => (
                    <option key={a.id} value={a.id}>
                      {a.name}
                    </option>
                  ))}
                </optgroup>
              );
            })}
          </select>
        </div>
        <div className="sm:col-span-2">
          <label className={labelClass}>Address</label>
          <input
            className={inputClass}
            value={form.address}
            onChange={(e) => set("address", e.target.value)}
            placeholder={mtr ? "Room PC IP or hostname" : "IP, hostname, or COM port"}
            required={mtr}
          />
        </div>
        <div>
          <label className={labelClass}>Poll rate (seconds)</label>
          <input
            type="number"
            className={inputClass}
            value={form.poll_rate_seconds}
            onChange={(e) => set("poll_rate_seconds", e.target.value)}
            min={1}
            placeholder="Default for this device type"
          />
        </div>
        {mtr ? (
          <div>
            <label className={labelClass} htmlFor="dev-winrm-port">WinRM port (optional)</label>
            <input
              id="dev-winrm-port"
              type="number"
              min={1}
              max={65535}
              className={inputClass}
              value={portTag}
              onChange={(e) => set("tags", withTag(form.tags, "port", e.target.value))}
              placeholder="5986"
            />
          </div>
        ) : (
          <div>
            <label className={labelClass}>Baud rate (serial)</label>
            <input
              type="number"
              className={inputClass}
              value={form.baud_rate}
              onChange={(e) => set("baud_rate", e.target.value)}
              placeholder="9600"
            />
          </div>
        )}
        <div>
          <label className={labelClass}>Username</label>
          <input
            className={inputClass}
            value={form.username}
            onChange={(e) => set("username", e.target.value)}
            autoComplete="off"
            placeholder={isEdit ? "(leave blank to keep)" : mtr ? "Local account on the room PC" : ""}
            required={mtr && !isEdit}
          />
        </div>
        <div>
          <label className={labelClass}>Password</label>
          <input
            type="password"
            className={inputClass}
            value={form.password}
            onChange={(e) => set("password", e.target.value)}
            autoComplete="new-password"
            placeholder={isEdit ? "(leave blank to keep)" : ""}
            required={mtr && !isEdit}
          />
        </div>
        {!mtr && (<>
        <div>
          <label className={labelClass}>Power on (watts)</label>
          <input
            type="number"
            step="0.1"
            min={0}
            className={inputClass}
            value={form.power_watts_on}
            onChange={(e) => set("power_watts_on", e.target.value)}
            placeholder="e.g. 300"
          />
          <p className="mt-1 text-[11px] text-muted-foreground">
            Nameplate consumption when the device is on. Feeds the Power report.
          </p>
        </div>
        <div>
          <label className={labelClass}>Power standby (watts)</label>
          <input
            type="number"
            step="0.1"
            min={0}
            className={inputClass}
            value={form.power_watts_standby}
            onChange={(e) => set("power_watts_standby", e.target.value)}
            placeholder="e.g. 8"
          />
          <p className="mt-1 text-[11px] text-muted-foreground">
            Standby / soft-off draw. Used to calculate savings from nightly power-down.
          </p>
        </div>
        </>)}
      </div>

      <details
        className="rounded-md border bg-muted/30 p-3"
        open={
          // Auto-open the section when there's existing CMDB data so the
          // operator can see it at a glance during edit. Stays collapsed
          // for pristine create-mode forms so the section doesn't dominate
          // the modal for people just adding a device.
          !!form.asset_tag ||
          !!form.asset_manufacturer ||
          !!form.asset_model ||
          !!form.asset_serial ||
          !!form.asset_purchase_date ||
          !!form.asset_warranty_end ||
          !!form.asset_notes
        }
      >
        <summary className="cursor-pointer text-xs font-medium text-muted-foreground uppercase tracking-wide">
          Physical inventory (CMDB)
        </summary>
        <p className="mt-2 text-[11px] text-muted-foreground">
          Optional. Fill any of these to catalogue this device in the asset
          register (warranty, serial, purchase history). {form.asset_id
            ? "The linked asset row will be updated."
            : "A new asset row will be created and linked."}
        </p>
        {/*
          Pull from device — shows in edit mode whenever we can extract at
          least one field from the device (via tags, protocol, or type).
          The click merges those fields into the form; existing operator
          input isn't clobbered — asset_manufacturer/model/serial only
          write when they'd land a non-empty value, and category only
          fills when the operator hasn't picked one yet.
        */}
        {isEdit &&
          initial &&
          Object.keys(
            pullFromDeviceTags(
              adapters,
              initial.tags,
              initial.protocol,
              initial.type,
              telemetryMetrics,
              telemetryLensMetrics
            )
          ).length > 0 && (
            <div className="mt-2 flex items-center justify-between gap-3 rounded border border-dashed bg-background/60 px-3 py-2 text-[11px] text-muted-foreground">
              <span>
                The bridge discovered inventory info from this device on
                connect. Pull it in?
              </span>
              <Button
                type="button"
                variant="outline"
                size="sm"
                onClick={() => {
                  const t = pullFromDeviceTags(
                    adapters,
                    initial.tags,
                    initial.protocol,
                    initial.type,
                    telemetryMetrics,
                    telemetryLensMetrics
                  );
                  setForm((f) => ({
                    ...f,
                    asset_manufacturer:
                      t.manufacturer ?? f.asset_manufacturer,
                    asset_model: t.model ?? f.asset_model,
                    asset_serial: t.serial ?? f.asset_serial,
                    // Category is only filled when the operator hasn't
                    // picked one — pulling shouldn't overwrite an
                    // explicit choice.
                    asset_category:
                      f.asset_category || (t.category ?? f.asset_category),
                    asset_notes: mergeNotes(f.asset_notes, t.notes ?? []),
                  }));
                }}
              >
                Pull from device
              </Button>
            </div>
          )}
        <div className="mt-3 grid gap-3 sm:grid-cols-2">
          <div>
            <label className={labelClass}>Asset tag</label>
            <input
              className={inputClass}
              value={form.asset_tag}
              onChange={(e) => set("asset_tag", e.target.value)}
              placeholder="AV-042"
            />
          </div>
          <div>
            <label className={labelClass}>Category</label>
            <select
              className={inputClass}
              value={form.asset_category}
              onChange={(e) => set("asset_category", e.target.value)}
            >
              <option value="">— Auto from device type —</option>
              {ASSET_CATEGORIES.map((c) => (
                <option key={c} value={c}>
                  {c.replace("_", " ")}
                </option>
              ))}
            </select>
          </div>
          <div>
            <label className={labelClass}>Manufacturer</label>
            <input
              className={inputClass}
              value={form.asset_manufacturer}
              onChange={(e) => set("asset_manufacturer", e.target.value)}
              placeholder="Sony"
            />
          </div>
          <div>
            <label className={labelClass}>Model</label>
            <input
              className={inputClass}
              value={form.asset_model}
              onChange={(e) => set("asset_model", e.target.value)}
              placeholder="FW-65BZ40H"
            />
          </div>
          <div>
            <label className={labelClass}>Serial number</label>
            <input
              className={inputClass}
              value={form.asset_serial}
              onChange={(e) => set("asset_serial", e.target.value)}
            />
          </div>
          <div>
            <label className={labelClass}>Status</label>
            <select
              className={inputClass}
              value={form.asset_status}
              onChange={(e) => set("asset_status", e.target.value)}
            >
              <option value="">— Default (in service) —</option>
              {ASSET_STATUSES.map((s) => (
                <option key={s.key} value={s.key}>
                  {s.label}
                </option>
              ))}
            </select>
          </div>
          <div>
            <label className={labelClass}>Purchase date</label>
            <input
              type="date"
              className={inputClass}
              value={form.asset_purchase_date}
              onChange={(e) => set("asset_purchase_date", e.target.value)}
            />
          </div>
          <div>
            <label className={labelClass}>Warranty end</label>
            <input
              type="date"
              className={inputClass}
              value={form.asset_warranty_end}
              onChange={(e) => set("asset_warranty_end", e.target.value)}
            />
          </div>
          <div className="sm:col-span-2">
            <label className={labelClass}>Notes</label>
            <textarea
              className={textareaClass}
              rows={2}
              value={form.asset_notes}
              onChange={(e) => set("asset_notes", e.target.value)}
              placeholder="Purchased under PO#1234 — spare bulb in AV cupboard."
            />
          </div>
        </div>
      </details>

      {/* A directly read Teams Room is read-only: no commands. */}
      {!mtr && (
      <details
        className="rounded-md border bg-muted/30 p-3"
        // Open when there's something to see, and always for Tesira — its
        // commands are defined here rather than built into the adapter.
        open={form.commands.length > 0 || form.protocol === "tesira"}
      >
        <summary className="cursor-pointer text-xs font-medium text-muted-foreground uppercase tracking-wide">
          Commands{form.commands.length > 0 ? ` (${form.commands.length})` : ""}
        </summary>
        <div className="mt-3">
          <CommandEditor
            rows={form.commands}
            onChange={(rows) => set("commands", rows)}
            protocol={form.protocol}
            instanceTags={form.protocol === "tesira" ? initial?.capabilities?.instance_tags ?? [] : undefined}
          />
        </div>
      </details>
      )}

      {/* Readings (subscriptions) are only consumed by the Tesira adapter;
          still shown for other protocols if a device already has some, so
          nothing is hidden from the operator. */}
      {(form.protocol === "tesira" || form.subscriptions.length > 0) && (
        <details
          className="rounded-md border bg-muted/30 p-3"
          open={form.subscriptions.length > 0 || form.protocol === "tesira"}
        >
          <summary className="cursor-pointer text-xs font-medium text-muted-foreground uppercase tracking-wide">
            Readings{form.subscriptions.length > 0 ? ` (${form.subscriptions.length})` : ""}
          </summary>
          <div className="mt-3">
            <SubscriptionEditor
              rows={form.subscriptions}
              onChange={(rows) => set("subscriptions", rows)}
              instanceTags={form.protocol === "tesira" ? initial?.capabilities?.instance_tags ?? [] : undefined}
            />
          </div>
        </details>
      )}

      <details className="rounded-md border bg-muted/30 p-3" open={form.tags.length > 0}>
        <summary className="cursor-pointer text-xs font-medium text-muted-foreground uppercase tracking-wide">
          Tags{form.tags.length > 0 ? ` (${form.tags.length})` : ""}
        </summary>
        <div className="mt-3">
          <TagEditor rows={form.tags} onChange={(rows) => set("tags", rows)} protocol={form.protocol} />
        </div>
      </details>

      {/* Repeated by the buttons: the form is long, and an error shown only
          at the top is easy to miss after pressing Save. */}
      {error && (
        <div role="alert" className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-sm [color:hsl(var(--destructive))]">
          {error}
        </div>
      )}

      <div className="flex items-center justify-end gap-2 pt-2 border-t">
        <Button type="button" variant="ghost" onClick={onCancel} disabled={submitting}>
          Cancel
        </Button>
        <Button type="submit" disabled={submitting || loadingLookups}>
          {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
          {mode === "create" ? "Create device" : "Save changes"}
        </Button>
      </div>
    </form>
  );
}
