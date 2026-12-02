"use client";

import { useState } from "react";
import { Loader2, Search } from "lucide-react";
import { Button } from "@/components/ui/button";
import { api, lookupPostcode } from "@/lib/api";
import type { BusinessUnit } from "@/lib/api";
import type { NamedRow } from "@/lib/types";

export type HierarchyKind = "region" | "location" | "building" | "room";
export type HierarchyMode = "create" | "edit";

// Initial values used in edit mode. Building entries can also carry
// address, timezone, and optional coords; the form ignores those fields
// for other kinds. Region entries can also carry a business_unit_id
// pre-selection.
export interface HierarchyEditInitial {
  id: string;
  name: string;
  address?: string;
  timezone?: string;
  latitude?: number;
  longitude?: number;
  business_unit_id?: string;
}

interface HierarchyFormProps {
  kind: HierarchyKind;
  mode?: HierarchyMode;
  // Edit: pre-fill the form with current values.
  initial?: HierarchyEditInitial;
  // Create: parent id required for everything except "region". The page
  // passes it pre-filled so the operator never picks the wrong parent.
  parentId?: string;
  parentLabel?: string;
  // Optional list of Business Units for the region picker. When null /
  // undefined the picker is hidden — used to keep the BU tier invisible
  // for tenants where the feature flag is off.
  businessUnits?: BusinessUnit[] | null;
  onCancel: () => void;
  onSuccess: (saved: NamedRow) => void;
}

const labelClass =
  "text-xs font-medium text-muted-foreground uppercase tracking-wide";
const inputClass =
  "h-9 w-full rounded-md border border-input bg-background px-3 text-sm shadow-sm focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring";

export function HierarchyForm({
  kind,
  mode = "create",
  initial,
  parentId,
  parentLabel,
  businessUnits,
  onCancel,
  onSuccess,
}: HierarchyFormProps) {
  const [name, setName] = useState(initial?.name ?? "");
  const [address, setAddress] = useState(initial?.address ?? "");
  const [timezone, setTimezone] = useState(initial?.timezone ?? "");
  // Region BU picker — always defined, but only rendered when a BU list
  // is supplied AND kind === "region". Empty string = unassigned. Send
  // as null on the wire in edit mode to explicitly clear the assignment.
  const [businessUnitID, setBusinessUnitID] = useState(
    initial?.business_unit_id ?? ""
  );
  const showBUPicker =
    kind === "region" && businessUnits && businessUnits.length > 0;
  // Coords are strings in the form so the user can clear them independently
  // and so partially-typed input (e.g. a lone minus sign) doesn't fight
  // React's controlled number inputs. Parsed to floats on submit.
  const [latitude, setLatitude] = useState(
    typeof initial?.latitude === "number" ? String(initial.latitude) : ""
  );
  const [longitude, setLongitude] = useState(
    typeof initial?.longitude === "number" ? String(initial.longitude) : ""
  );
  // Postcode lookup fills the coordinates from OS Code-Point Open, served
  // by our own cloud (no third-party geocoder). GB only.
  const [postcode, setPostcode] = useState("");
  const [lookingUp, setLookingUp] = useState(false);
  const [lookupError, setLookupError] = useState<string | null>(null);
  const [lookupHit, setLookupHit] = useState<string | null>(null);
  const [submitting, setSubmitting] = useState(false);
  const [error, setError] = useState<string | null>(null);

  const isEdit = mode === "edit";
  const needsParent = !isEdit && kind !== "region";

  // Parse the two coord inputs into a wire-ready payload. Rejects
  // partial pairs (one filled, one blank) so the backend never sees an
  // asymmetric value. Returns { coords: null } when both blank and the
  // caller can decide whether to clear or leave alone.
  const parseCoords = (): {
    ok: boolean;
    lat?: number;
    lon?: number;
    both_blank: boolean;
    err?: string;
  } => {
    const latStr = latitude.trim();
    const lonStr = longitude.trim();
    if (!latStr && !lonStr) return { ok: true, both_blank: true };
    if (!latStr || !lonStr) {
      return {
        ok: false,
        both_blank: false,
        err: "Enter both latitude and longitude, or clear both.",
      };
    }
    const lat = Number(latStr);
    const lon = Number(lonStr);
    if (!Number.isFinite(lat) || !Number.isFinite(lon)) {
      return { ok: false, both_blank: false, err: "Coordinates must be numeric." };
    }
    if (lat < -90 || lat > 90 || lon < -180 || lon > 180) {
      return {
        ok: false,
        both_blank: false,
        err: "Latitude must be -90..90 and longitude -180..180.",
      };
    }
    return { ok: true, both_blank: false, lat, lon };
  };

  const handleFindPostcode = async () => {
    const q = postcode.trim();
    setLookupHit(null);
    if (!q) {
      setLookupError("Enter a postcode first.");
      return;
    }
    if (/^bt/i.test(q.replace(/\s+/g, ""))) {
      setLookupError("Northern Ireland postcodes aren't included — enter coordinates manually.");
      return;
    }
    setLookupError(null);
    setLookingUp(true);
    try {
      const r = await lookupPostcode(q);
      if (r.ok) {
        setLatitude(r.lat.toFixed(6));
        setLongitude(r.lon.toFixed(6));
        setPostcode(r.postcode);
        setLookupHit(r.postcode);
        return;
      }
      switch (r.code) {
        case "northern_ireland":
          setLookupError("Northern Ireland postcodes aren't included — enter coordinates manually.");
          break;
        case "incomplete_postcode":
          setLookupError("Enter the full postcode, for example SW1A 1AA.");
          break;
        case "invalid_postcode":
          setLookupError("That isn't a valid UK postcode.");
          break;
        case "not_found":
          setLookupError(`Postcode ${q.toUpperCase()} wasn't found. Check it, or enter coordinates manually.`);
          break;
        default:
          setLookupError("Postcode lookup isn't available right now — enter coordinates manually.");
      }
    } finally {
      setLookingUp(false);
    }
  };

  const handleSubmit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!name.trim()) {
      setError("Name is required");
      return;
    }
    if (needsParent && !parentId) {
      setError("Parent is missing");
      return;
    }
    setError(null);
    setSubmitting(true);
    // Coord validation only matters for buildings; other kinds ignore it.
    const coords = kind === "building" ? parseCoords() : { ok: true, both_blank: true };
    if (!coords.ok) {
      setError(coords.err ?? "Invalid coordinates");
      setSubmitting(false);
      return;
    }
    try {
      let saved: { id: string; name?: string };
      if (isEdit) {
        if (!initial) throw new Error("missing initial value for edit");
        switch (kind) {
          case "region": {
            const body: { name?: string; business_unit_id?: string | null } = {
              name: name.trim(),
            };
            // Only send business_unit_id when the picker is on-screen —
            // otherwise the tenant's flag might be off and the field
            // would be a meaningless payload. Empty string clears; a
            // real value sets.
            if (showBUPicker) {
              body.business_unit_id = businessUnitID === "" ? null : businessUnitID;
            }
            saved = await api.updateRegion(initial.id, body);
            break;
          }
          case "location":
            saved = await api.updateLocation(initial.id, name.trim());
            break;
          case "building": {
            // On edit we need to be explicit about coord intent: user
            // wiped both fields = clear the stored pair; both filled =
            // update; nothing typed and nothing pre-filled = leave alone.
            const hadCoords =
              typeof initial.latitude === "number" &&
              typeof initial.longitude === "number";
            const buildingBody: {
              name: string;
              address: string;
              timezone: string;
              latitude?: number;
              longitude?: number;
              clear_coords?: boolean;
            } = {
              name: name.trim(),
              address: address.trim(),
              timezone: timezone.trim(),
            };
            if (coords.both_blank) {
              if (hadCoords) buildingBody.clear_coords = true;
            } else {
              buildingBody.latitude = coords.lat;
              buildingBody.longitude = coords.lon;
            }
            saved = await api.updateBuilding(initial.id, buildingBody);
            break;
          }
          case "room":
            saved = await api.updateRoom(initial.id, name.trim());
            break;
        }
        onSuccess({
          id: initial.id,
          name: name.trim(),
          parent_id: parentId,
        });
      } else {
        switch (kind) {
          case "region":
            saved = await api.createRegion(
              name.trim(),
              showBUPicker && businessUnitID !== ""
                ? { business_unit_id: businessUnitID }
                : undefined
            );
            break;
          case "location":
            saved = await api.createLocation(parentId!, name.trim());
            break;
          case "building":
            saved = await api.createBuilding({
              location_id: parentId!,
              name: name.trim(),
              address: address.trim() || undefined,
              timezone: timezone.trim() || undefined,
              latitude: coords.both_blank ? undefined : coords.lat,
              longitude: coords.both_blank ? undefined : coords.lon,
            });
            break;
          case "room":
            saved = await api.createRoom(parentId!, name.trim());
            break;
        }
        onSuccess({
          id: saved.id,
          name: saved.name ?? name.trim(),
          parent_id: parentId,
        });
      }
    } catch (e) {
      setError((e as Error).message);
    } finally {
      setSubmitting(false);
    }
  };

  return (
    <form onSubmit={handleSubmit} className="space-y-4">
      {error && (
        <div className="rounded-md border border-destructive/30 bg-destructive/5 px-3 py-2 text-sm [color:hsl(var(--destructive))]">
          {error}
        </div>
      )}

      {needsParent && parentLabel && (
        <div className="rounded-md border bg-muted/30 px-3 py-2 text-xs">
          <span className="text-muted-foreground">In </span>
          <span className="font-medium">{parentLabel}</span>
        </div>
      )}

      <div>
        <label className={labelClass}>Name</label>
        <input
          className={inputClass}
          value={name}
          onChange={(e) => setName(e.target.value)}
          autoFocus
          required
        />
      </div>

      {showBUPicker && (
        <div>
          <label className={labelClass}>Business unit (optional)</label>
          <select
            className={inputClass}
            value={businessUnitID}
            onChange={(e) => setBusinessUnitID(e.target.value)}
            disabled={submitting}
          >
            <option value="">— Unassigned —</option>
            {businessUnits!
              .slice()
              .sort((a, b) => a.name.localeCompare(b.name))
              .map((bu) => (
                <option key={bu.id} value={bu.id}>
                  {bu.name}
                </option>
              ))}
          </select>
          <p className="mt-1 text-[11px] text-muted-foreground">
            Assign this region to a business unit. Unassigned regions
            remain visible to unscoped users only.
          </p>
        </div>
      )}

      {kind === "building" && (
        <>
          <div>
            <label className={labelClass}>Address (optional)</label>
            <input
              className={inputClass}
              value={address}
              onChange={(e) => setAddress(e.target.value)}
              placeholder="123 Example Street"
            />
          </div>
          <div>
            <label className={labelClass}>Timezone (optional)</label>
            <input
              className={inputClass}
              value={timezone}
              onChange={(e) => setTimezone(e.target.value)}
              placeholder="Europe/London"
            />
          </div>
          <div className="space-y-2 rounded-md border border-border bg-muted/20 p-3">
            <label className={labelClass}>Map coordinates (optional)</label>
            <div>
              <label
                htmlFor="building-postcode"
                className="text-[10px] uppercase tracking-wide text-muted-foreground"
              >
                Postcode
              </label>
              <div className="flex gap-2">
                <input
                  id="building-postcode"
                  className={inputClass}
                  value={postcode}
                  onChange={(e) => {
                    setPostcode(e.target.value);
                    setLookupError(null);
                    setLookupHit(null);
                  }}
                  onKeyDown={(e) => {
                    // Enter finds the postcode rather than submitting the form.
                    if (e.key === "Enter") {
                      e.preventDefault();
                      void handleFindPostcode();
                    }
                  }}
                  placeholder="SW1A 1AA"
                  autoComplete="postal-code"
                  autoCapitalize="characters"
                />
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  className="h-9 shrink-0"
                  onClick={handleFindPostcode}
                  disabled={lookingUp || !postcode.trim()}
                >
                  {lookingUp ? (
                    <Loader2 className="h-3 w-3 animate-spin" />
                  ) : (
                    <Search className="h-3 w-3" />
                  )}
                  Find
                </Button>
              </div>
              {lookupHit && (
                <p className="mt-1 text-[11px] text-muted-foreground">
                  Coordinates set from {lookupHit}.
                </p>
              )}
              {lookupError && (
                <p className="mt-1 text-xs [color:hsl(var(--destructive))]">{lookupError}</p>
              )}
              <p className="mt-1 text-[10px] text-muted-foreground">
                Great Britain only. Contains OS data © Crown copyright and database right.
              </p>
            </div>
            <div className="grid grid-cols-2 gap-2">
              <div>
                <label className="text-[10px] uppercase tracking-wide text-muted-foreground">
                  Latitude
                </label>
                <input
                  className={inputClass}
                  value={latitude}
                  onChange={(e) => setLatitude(e.target.value)}
                  placeholder="51.5074"
                  inputMode="decimal"
                />
              </div>
              <div>
                <label className="text-[10px] uppercase tracking-wide text-muted-foreground">
                  Longitude
                </label>
                <input
                  className={inputClass}
                  value={longitude}
                  onChange={(e) => setLongitude(e.target.value)}
                  placeholder="-0.1278"
                  inputMode="decimal"
                />
              </div>
            </div>
            <p className="text-[11px] text-muted-foreground">
              Find by postcode or type the coordinates. Buildings with
              coordinates appear as pins on the Map view; leave both blank
              to hide from the map.
            </p>
          </div>
        </>
      )}

      <div className="flex items-center justify-end gap-2 pt-2 border-t">
        <Button type="button" variant="ghost" onClick={onCancel} disabled={submitting}>
          Cancel
        </Button>
        <Button type="submit" disabled={submitting}>
          {submitting && <Loader2 className="h-3.5 w-3.5 animate-spin" />}
          {isEdit ? "Save changes" : `Create ${kind}`}
        </Button>
      </div>
    </form>
  );
}
