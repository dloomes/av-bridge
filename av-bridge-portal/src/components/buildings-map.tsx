"use client";

// BuildingsMap renders a MapLibre map with a coloured pin per building. It
// lives in its own file so /map and other consumers can dynamic-import
// it with { ssr: false } — MapLibre GL touches `window` and DOM APIs on
// module load, which trips Next.js's server render pass otherwise.
//
// Everything the map loads is self-hosted: vector tiles (a UK extract of
// the Protomaps OpenStreetMap basemap) come from the cloud's
// /api/v1/maps/tiles endpoint, with the bearer header added in
// transformRequest; glyphs and sprites are static files under
// public/maps. No map data goes to a third-party map service.
//
// Data contract: caller passes buildings (already coord-filtered) and a
// map of building_name → worst device status. Anything without both
// lat/lon is expected to be filtered upstream; we still guard here.

import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import Link from "next/link";
import Map, {
  AttributionControl,
  Marker,
  NavigationControl,
  Popup,
  type MapRef,
} from "react-map-gl/maplibre";
import type {
  LngLatBoundsLike,
  RequestTransformFunction,
  StyleSpecification,
} from "maplibre-gl";
import "maplibre-gl/dist/maplibre-gl.css";
import { layers, namedFlavor } from "@protomaps/basemaps";
import { AlertCircle } from "lucide-react";
import { cn } from "@/lib/utils";
import {
  API_BASE,
  ApiError,
  api,
  authHeaders,
  handleUnauthorized,
  type MapTileJSON,
} from "@/lib/api";
import type { BuildingRow, DeviceStatus } from "@/lib/types";

// Map data credits: OpenStreetMap (ODbL) for the base map, Protomaps for
// the tiles and style, and Ordnance Survey (OGL) for postcode positions
// used to place buildings.
export const MAP_ATTRIBUTION = [
  '<a href="https://www.openstreetmap.org/copyright" target="_blank" rel="noopener noreferrer">© OpenStreetMap contributors</a>',
  '<a href="https://protomaps.com" target="_blank" rel="noopener noreferrer">Protomaps</a>',
  "Contains OS data © Crown copyright and database right",
];

// Source name the Protomaps layers point at.
const SOURCE = "protomaps";

// absoluteUrl resolves a path against the API origin (same origin unless
// NEXT_PUBLIC_AV_BRIDGE_HTTP points elsewhere). MapLibre needs absolute
// URLs for tiles, glyphs and sprites.
function absoluteUrl(path: string, base = API_BASE): string {
  // Plain string joining, not new URL(): URL() percent-encodes the
  // "{z}/{x}/{y}" tile template to "%7Bz%7D/…", so MapLibre never fills it
  // in and every tile request 400s (the blank UAT map).
  const joined = base + path;
  if (/^https?:\/\//i.test(joined)) return joined;
  return window.location.origin + (joined.startsWith("/") ? "" : "/") + joined;
}

function buildStyle(tj: MapTileJSON, dark: boolean): StyleSpecification {
  const origin = window.location.origin;
  return {
    version: 8,
    glyphs: `${origin}/maps/fonts/{fontstack}/{range}.pbf`,
    sprite: `${origin}/maps/sprites/${dark ? "dark" : "light"}`,
    sources: {
      [SOURCE]: {
        type: "vector",
        tiles: tj.tiles.map((t) => absoluteUrl(t)),
        minzoom: tj.minzoom,
        maxzoom: tj.maxzoom,
        bounds: tj.bounds,
      },
    },
    layers: layers(SOURCE, namedFlavor(dark ? "dark" : "light"), { lang: "en" }),
  };
}

// useDarkClass tracks the `dark` class on <html> (the wall display sets
// it) so the base map follows the portal theme.
function useDarkClass(): boolean {
  const [dark, setDark] = useState(false);
  useEffect(() => {
    const root = document.documentElement;
    const update = () => setDark(root.classList.contains("dark"));
    update();
    const obs = new MutationObserver(update);
    obs.observe(root, { attributes: true, attributeFilter: ["class"] });
    return () => obs.disconnect();
  }, []);
  return dark;
}

// Worst-first — the same precedence the overview tiles use. Consuming
// pages compute per-building worst status via the shared helper so the
// map and the tile grid never disagree.
type WorstStatus = DeviceStatus;

const STATUS_TINT: Record<WorstStatus, { pin: string; ring: string; label: string }> = {
  offline: {
    pin: "bg-destructive text-destructive-foreground",
    ring: "ring-destructive/40",
    label: "Offline",
  },
  unknown: {
    pin: "bg-muted text-muted-foreground",
    ring: "ring-border",
    label: "Unknown",
  },
  switched_off: {
    pin: "bg-sky-500 text-white",
    ring: "ring-sky-500/40",
    label: "Switched off",
  },
  online: {
    pin: "bg-success text-success-foreground",
    ring: "ring-success/40",
    label: "Online",
  },
};

export interface BuildingsMapEntry {
  building: BuildingRow;
  worst: WorstStatus;
  totals: {
    total: number;
    online: number;
    offline: number;
    unknown: number;
  };
}

interface BuildingsMapProps {
  entries: BuildingsMapEntry[];
  className?: string;
}

export function BuildingsMap({ entries, className }: BuildingsMapProps) {
  const mapRef = useRef<MapRef | null>(null);
  const [openId, setOpenId] = useState<string | null>(null);
  // The map is only safe to command (fitBounds, flyTo) after its `load`
  // event fires — before then the underlying maplibre-gl instance rejects
  // camera calls silently. We track load state so the fit-to-bounds
  // effect can wait for the map to be ready on first mount.
  const [mapLoaded, setMapLoaded] = useState(false);
  const dark = useDarkClass();

  // Map setup: the cloud's tiles.json says whether this server has map
  // tiles at all. Any failure (404 = not set up, or unreachable) shows the
  // "map isn't set up" panel instead of a broken map.
  const [tiles, setTiles] = useState<
    | { state: "loading" }
    | { state: "ready"; tj: MapTileJSON }
    | { state: "unavailable" | "forbidden" | "error" }
  >({ state: "loading" });
  useEffect(() => {
    const ctl = new AbortController();
    api
      .getMapTiles(ctl.signal)
      .then((tj) => setTiles({ state: "ready", tj }))
      .catch((e: unknown) => {
        if ((e as Error)?.name === "AbortError") return;
        const status = e instanceof ApiError ? e.status : 0;
        setTiles({
          state: status === 403 ? "forbidden" : status === 404 ? "unavailable" : "error",
        });
      });
    return () => ctl.abort();
  }, []);

  const mapStyle = useMemo(
    () => (tiles.state === "ready" ? buildStyle(tiles.tj, dark) : null),
    [tiles, dark]
  );

  // Tile requests go to our API, so they carry the session's bearer token
  // (and the vendor customer scope). Nothing else gets the header.
  const transformRequest = useCallback<RequestTransformFunction>((url) => {
    if (url.startsWith(absoluteUrl("/api/v1/maps/"))) {
      return { url, headers: authHeaders() };
    }
    return undefined;
  }, []);

  // Filter down to plottable entries once — a caller might pass rows
  // whose coords haven't been set yet.
  const plottable = useMemo(
    () =>
      entries.filter(
        (e): e is BuildingsMapEntry =>
          typeof e.building.latitude === "number" &&
          typeof e.building.longitude === "number"
      ),
    [entries]
  );

  const bounds = useMemo<LngLatBoundsLike | null>(() => {
    if (plottable.length === 0) return null;
    let minLon = Infinity,
      maxLon = -Infinity,
      minLat = Infinity,
      maxLat = -Infinity;
    for (const e of plottable) {
      const lon = e.building.longitude!;
      const lat = e.building.latitude!;
      if (lon < minLon) minLon = lon;
      if (lon > maxLon) maxLon = lon;
      if (lat < minLat) minLat = lat;
      if (lat > maxLat) maxLat = lat;
    }
    return [
      [minLon, minLat],
      [maxLon, maxLat],
    ];
  }, [plottable]);

  // Whenever the bounds materially change, re-fit. Zooming out to the
  // whole world when the first building lands is jarring, so a single
  // pin flies to a sensible zoom instead. Guarded on mapLoaded so the
  // very first fit (which happens on initial mount) isn't dropped.
  useEffect(() => {
    if (!mapRef.current || !mapLoaded) return;
    if (plottable.length === 1) {
      const only = plottable[0];
      mapRef.current.flyTo({
        center: [only.building.longitude!, only.building.latitude!],
        zoom: 13,
        essential: true,
      });
      return;
    }
    if (bounds) {
      mapRef.current.fitBounds(bounds, {
        padding: 80,
        duration: 600,
        maxZoom: 14,
      });
    }
  }, [bounds, plottable, mapLoaded]);

  if (tiles.state === "loading") {
    return (
      <div
        className={cn(
          "min-h-[420px] animate-pulse rounded-lg border border-border bg-muted/30",
          className
        )}
      />
    );
  }

  if (tiles.state !== "ready" || !mapStyle) {
    const message =
      tiles.state === "forbidden"
        ? {
            title: "You don't have permission to view the map",
            body: "Ask an administrator for access to the dashboard views.",
          }
        : tiles.state === "error"
          ? {
              title: "The map is unavailable right now",
              body: "The map tiles couldn't be loaded from the server. Try again in a few minutes.",
            }
          : null;
    return (
      <div
        className={cn(
          // Height is set by the caller via className so a single knob
          // on the page controls the map's vertical footprint. A modest
          // fallback keeps the empty-state readable if no className is
          // supplied.
          "flex min-h-[420px] items-center justify-center rounded-lg border border-dashed border-border bg-muted/30 px-6 text-center",
          className
        )}
      >
        <div className="max-w-md space-y-2">
          <AlertCircle className="mx-auto h-8 w-8 text-muted-foreground" />
          {message ? (
            <>
              <div className="text-sm font-medium">{message.title}</div>
              <p className="text-xs text-muted-foreground">{message.body}</p>
            </>
          ) : (
            <>
              <div className="text-sm font-medium">The map isn&apos;t set up on this portal</div>
              <p className="text-xs text-muted-foreground">
                The map tiles aren&apos;t available from the server. Ops need to
                upload the UK map files and set <code>MAPS_BUCKET</code> on the
                cloud service.
              </p>
            </>
          )}
        </div>
      </div>
    );
  }

  if (plottable.length === 0) {
    return (
      <div
        className={cn(
          "flex min-h-[420px] items-center justify-center rounded-lg border border-dashed border-border bg-muted/30 px-6 text-center",
          className
        )}
      >
        <div className="max-w-md space-y-2">
          <AlertCircle className="mx-auto h-8 w-8 text-muted-foreground" />
          <div className="text-sm font-medium">No buildings on the map yet</div>
          <p className="text-xs text-muted-foreground">
            Add latitude and longitude to a building on the Locations page
            and it will appear here.
          </p>
        </div>
      </div>
    );
  }

  const openEntry = openId ? plottable.find((e) => e.building.id === openId) : null;

  return (
    <div
      className={cn(
        // Height is set by the caller via className — a single knob on
        // the page controls the map's vertical footprint. Map itself
        // fills this wrapper via height: 100%.
        "relative min-h-[420px] overflow-hidden rounded-lg border border-border",
        className
      )}
    >
      <Map
        ref={mapRef}
        // Protomaps basemap (light, or dark when the portal is dark) over
        // our own UK tile archive.
        mapStyle={mapStyle}
        transformRequest={transformRequest}
        initialViewState={{
          longitude: plottable[0].building.longitude!,
          latitude: plottable[0].building.latitude!,
          zoom: 10,
        }}
        style={{ width: "100%", height: "100%" }}
        attributionControl={false}
        onLoad={() => setMapLoaded(true)}
        // A failed tile shouldn't take the page down (MapLibre retries on
        // the next pan/zoom), but a 401 means the session has ended: hand
        // it to the same sign-out path as every other API call.
        onError={(e) => {
          const status = (e.error as { status?: number } | undefined)?.status;
          if (status === 401) {
            handleUnauthorized("/api/v1/maps/tiles");
            return;
          }
          console.warn("map:", e.error?.message ?? e);
        }}
      >
        <AttributionControl customAttribution={MAP_ATTRIBUTION} compact={false} />
        <NavigationControl position="top-right" showCompass={false} />
        {plottable.map((e) => {
          const tint = STATUS_TINT[e.worst];
          return (
            <Marker
              key={e.building.id}
              longitude={e.building.longitude!}
              latitude={e.building.latitude!}
              anchor="bottom"
              onClick={(ev) => {
                ev.originalEvent.stopPropagation();
                setOpenId(e.building.id);
              }}
            >
              <button
                type="button"
                aria-label={`${e.building.name} — ${tint.label}`}
                className={cn(
                  "grid h-8 w-8 -translate-y-2 place-items-center rounded-full text-xs font-semibold shadow-md ring-2 ring-white transition hover:scale-110",
                  tint.pin
                )}
              >
                {e.totals.total}
              </button>
            </Marker>
          );
        })}
        {openEntry && (
          <Popup
            longitude={openEntry.building.longitude!}
            latitude={openEntry.building.latitude!}
            anchor="top"
            offset={12}
            onClose={() => setOpenId(null)}
            closeButton={true}
            closeOnClick={false}
            className="[&_.maplibregl-popup-content]:rounded-md [&_.maplibregl-popup-content]:bg-card [&_.maplibregl-popup-content]:text-foreground [&_.maplibregl-popup-content]:shadow-lg [&_.maplibregl-popup-content]:border [&_.maplibregl-popup-content]:border-border [&_.maplibregl-popup-tip]:!border-t-card"
          >
            <div className="min-w-[220px] space-y-2 p-1">
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0">
                  <div className="truncate text-sm font-semibold">
                    {openEntry.building.name}
                  </div>
                  {openEntry.building.address && (
                    <div className="mt-0.5 truncate text-[11px] text-muted-foreground">
                      {openEntry.building.address}
                    </div>
                  )}
                </div>
                <span
                  className={cn(
                    "inline-flex shrink-0 items-center rounded-full px-2 py-0.5 text-[10px] font-semibold ring-1",
                    STATUS_TINT[openEntry.worst].pin,
                    STATUS_TINT[openEntry.worst].ring
                  )}
                >
                  {STATUS_TINT[openEntry.worst].label}
                </span>
              </div>
              <div className="grid grid-cols-4 gap-1 text-center text-[10px]">
                <MiniStat label="Total" value={openEntry.totals.total} />
                <MiniStat
                  label="Off"
                  value={openEntry.totals.offline}
                  tone={openEntry.totals.offline > 0 ? "danger" : undefined}
                />
                <MiniStat label="On" value={openEntry.totals.online} tone="ok" />
              </div>
              <Link
                href={`/devices?building=${encodeURIComponent(openEntry.building.name)}`}
                className="block rounded-md border border-border bg-background px-2 py-1.5 text-center text-xs font-medium text-foreground transition-colors hover:bg-muted"
              >
                View devices →
              </Link>
            </div>
          </Popup>
        )}
      </Map>
    </div>
  );
}

function MiniStat({
  label,
  value,
  tone,
}: {
  label: string;
  value: number;
  tone?: "ok" | "warn" | "danger";
}) {
  return (
    <div
      className={cn(
        "rounded border px-1 py-0.5",
        tone === "danger" && "border-destructive/30 text-destructive",
        tone === "warn" && "border-warning/40 text-warning",
        tone === "ok" && "border-success/30 text-success",
        !tone && "border-border text-muted-foreground"
      )}
    >
      <div className="text-[9px] uppercase tracking-wider opacity-70">{label}</div>
      <div className="font-semibold text-foreground">{value}</div>
    </div>
  );
}
