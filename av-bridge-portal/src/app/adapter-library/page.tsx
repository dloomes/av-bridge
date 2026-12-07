"use client";

import { useCallback, useEffect, useMemo, useState } from "react";
import Link from "next/link";
import { Library, Loader2 } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent } from "@/components/ui/card";
import { Skeleton } from "@/components/ui/skeleton";
import { useToast } from "@/components/toast";
import { api } from "@/lib/api";
import { apiMessage } from "@/lib/api-error";
import {
  DEVICE_TYPE_LABELS,
  type AdapterLibrary,
  type AdapterLibraryItem,
  type DeviceType,
} from "@/lib/types";
import { formatRelative } from "@/lib/utils";

// The customer's adapter library: which device adapters and cloud
// integrations they can use. Involve users switch them on and off here;
// customers see what they have.

type Group = AdapterLibraryItem["kind"];

const GROUPS: { kind: Group; label: string; blurb: string }[] = [
  { kind: "vendor", label: "Vendor adapters", blurb: "Native adapters for each manufacturer's devices." },
  { kind: "integration", label: "Cloud integrations", blurb: "Devices read through a manufacturer's cloud, not a Collector." },
  { kind: "transport", label: "Generic transports", blurb: "Building blocks for devices without a dedicated adapter." },
  { kind: "probe", label: "Probes", blurb: "Reachability checks." },
];

function typeLabel(t: string): string {
  return DEVICE_TYPE_LABELS[t as DeviceType] ?? t.charAt(0).toUpperCase() + t.slice(1).replace(/_/g, " ");
}

function devices(n: number): string {
  return `${n} ${n === 1 ? "device" : "devices"}`;
}

export default function AdapterLibraryPage() {
  const { toast } = useToast();
  const [lib, setLib] = useState<AdapterLibrary | null>(null);
  const [loadError, setLoadError] = useState<string | null>(null);
  const [saving, setSaving] = useState<string | null>(null);

  const load = useCallback(async (signal?: AbortSignal) => {
    try {
      const l = await api.getAdapterLibrary(signal);
      if (!signal?.aborted) {
        setLib(l);
        setLoadError(null);
      }
    } catch (e) {
      if (!signal?.aborted) setLoadError(apiMessage(e));
    }
  }, []);

  useEffect(() => {
    const ctrl = new AbortController();
    void load(ctrl.signal);
    return () => ctrl.abort();
  }, [load]);

  const grouped = useMemo(() => {
    const g = new Map<Group, AdapterLibraryItem[]>();
    for (const it of lib?.items ?? []) {
      const list = g.get(it.kind) ?? [];
      list.push(it);
      g.set(it.kind, list);
    }
    for (const list of g.values()) {
      list.sort(
        (a, b) => (a.vendor ?? "").localeCompare(b.vendor ?? "") || a.name.localeCompare(b.name)
      );
    }
    return g;
  }, [lib]);

  const canManage = !!lib?.can_manage;
  const enabledCount = lib?.items.filter((i) => i.enabled).length ?? 0;

  async function toggle(it: AdapterLibraryItem) {
    setSaving(it.id);
    try {
      await api.setAdapterEnabled(it.id, !it.enabled);
      toast({
        title: `${it.name} ${it.enabled ? "switched off" : "switched on"}`,
        variant: "success",
      });
      await load();
    } catch (e) {
      toast({ title: `Couldn't change ${it.name}`, description: apiMessage(e), variant: "destructive" });
    } finally {
      setSaving(null);
    }
  }

  return (
    <div className="min-h-app">
      <div className="max-w-5xl mx-auto p-6 space-y-4">
        <header className="flex items-center gap-3">
          <div className="h-9 w-9 rounded-md bg-primary/10 flex items-center justify-center">
            <Library aria-hidden="true" className="h-4 w-4 text-primary" />
          </div>
          <div>
            <h1 className="text-2xl font-semibold leading-tight">Adapter library</h1>
            <p className="text-sm text-muted-foreground leading-tight">
              {canManage
                ? "Switch adapters on or off for this customer. An adapter in use can't be switched off."
                : "The device adapters and integrations enabled for you. Contact Involve to add more adapters."}
            </p>
          </div>
        </header>

        {loadError && (
          <p role="alert" className="text-sm text-destructive">
            Could not load the adapter library: {loadError}
          </p>
        )}

        {lib === null && !loadError && (
          <div className="space-y-2">
            {[0, 1, 2, 3].map((i) => (
              <Skeleton key={i} className="h-14 w-full" />
            ))}
          </div>
        )}

        {lib && !canManage && enabledCount === 0 && (
          <Card>
            <CardContent className="p-6 text-sm text-muted-foreground">
              No adapters are enabled yet. Contact Involve to add adapters.
            </CardContent>
          </Card>
        )}

        {lib &&
          GROUPS.filter((g) => (grouped.get(g.kind)?.length ?? 0) > 0).map((g) => (
            <section key={g.kind} className="space-y-2">
              <div>
                <h2 className="text-sm font-semibold">{g.label}</h2>
                <p className="text-xs text-muted-foreground">{g.blurb}</p>
              </div>
              <Card>
                <CardContent className="p-0 divide-y">
                  {grouped.get(g.kind)!.map((it) => (
                    <LibraryRow
                      key={it.id}
                      item={it}
                      canManage={canManage}
                      saving={saving === it.id}
                      onToggle={() => void toggle(it)}
                    />
                  ))}
                </CardContent>
              </Card>
            </section>
          ))}

        {lib && !canManage && enabledCount > 0 && (
          <p className="text-sm text-muted-foreground">
            Contact Involve to add more adapters. What each adapter does is on the{" "}
            <Link href="/adapters" className="text-primary hover:underline">
              Adapters
            </Link>{" "}
            page.
          </p>
        )}
      </div>
    </div>
  );
}

function LibraryRow({
  item: it,
  canManage,
  saving,
  onToggle,
}: {
  item: AdapterLibraryItem;
  canManage: boolean;
  saving: boolean;
  onToggle: () => void;
}) {
  // Switching off is refused while in use; say why on the disabled switch.
  let lockedReason: string | null = null;
  if (it.enabled && it.connected) {
    lockedReason = "Connected — disconnect it on the Integrations page before switching it off.";
  } else if (it.enabled && it.in_use > 0) {
    lockedReason = `In use by ${devices(it.in_use)} — move or delete them before switching it off.`;
  }

  return (
    <div className="flex items-start gap-4 px-4 py-3">
      <div className="min-w-0 flex-1 space-y-1">
        <div className="flex flex-wrap items-center gap-2">
          <span className="font-medium leading-tight">{it.name}</span>
          {it.vendor && <span className="text-xs text-muted-foreground">{it.vendor}</span>}
          {canManage && !it.enabled && <Badge variant="secondary">Off</Badge>}
          {it.in_use > 0 && <Badge variant="outline">{devices(it.in_use)}</Badge>}
          {it.connected && <Badge variant="success">Connected</Badge>}
        </div>
        <p className="text-xs text-muted-foreground line-clamp-2">{it.description}</p>
        <div className="flex flex-wrap items-center gap-1">
          {it.device_types.map((t) => (
            <Badge key={t} variant="secondary" className="text-[10px]">
              {typeLabel(t)}
            </Badge>
          ))}
          {canManage && it.enabled && it.enabled_at && (
            <span className="text-[11px] text-muted-foreground">
              Enabled {formatRelative(it.enabled_at)}
              {it.enabled_by ? ` by ${it.enabled_by}` : " at upgrade"}
            </span>
          )}
        </div>
      </div>
      {canManage && (
        <div className="flex items-center gap-2 pt-0.5" title={lockedReason ?? undefined}>
          {saving && <Loader2 aria-hidden="true" className="h-4 w-4 animate-spin text-muted-foreground" />}
          <button
            type="button"
            role="switch"
            aria-checked={it.enabled}
            aria-label={`${it.name} enabled`}
            aria-describedby={lockedReason ? `lock-${it.id}` : undefined}
            disabled={saving || lockedReason !== null}
            onClick={onToggle}
            className={`shrink-0 relative inline-flex h-6 w-11 items-center rounded-full transition-colors focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 disabled:cursor-not-allowed disabled:opacity-50 ${
              it.enabled ? "bg-[color:hsl(var(--success))]" : "bg-muted"
            }`}
          >
            <span
              aria-hidden="true"
              className={`inline-block h-5 w-5 rounded-full bg-white shadow transition-transform ${
                it.enabled ? "translate-x-5" : "translate-x-0.5"
              }`}
            />
          </button>
          {lockedReason && (
            <span id={`lock-${it.id}`} className="sr-only">
              {lockedReason}
            </span>
          )}
        </div>
      )}
    </div>
  );
}
