"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useEffect, useRef, useState } from "react";
import {
  Activity as ActivityIcon,
  BarChart3,
  Bell,
  Boxes,
  Building2,
  ChevronRight,
  Cpu,
  Download as DownloadIcon,
  HeartPulse,
  History,
  LayoutDashboard,
  LayoutGrid,
  Map as MapIcon,
  MapPin,
  Menu,
  Moon,
  Palette,
  Plug,
  Library,
  Puzzle,
  Radio,
  Signpost,
  Server,
  ShieldCheck,
  Tags,
  Users,
  KeyRound,
  Key,
  X,
} from "lucide-react";
import { LocationNav } from "@/components/location-nav";
import { useBranding } from "@/components/branding-provider";
import { usePolling } from "@/hooks/usePolling";
import { useSession } from "@/hooks/useSession";
import { isProductionEnv } from "@/lib/env";
import { api } from "@/lib/api";
import { hasPermission } from "@/lib/session";
import { cn } from "@/lib/utils";
import { UserMenu } from "@/components/user-menu";
import type { AlertsSummary } from "@/lib/types";
import { PRODUCT_NAME } from "@/lib/brand";

// NavItem groups per-section entries with an optional badge. Grouping keeps
// the sidebar scannable — one glance says "this is Monitor, that is Manage."
//
// requires: string — the permission key needed for this item to appear. If
// omitted the item is always visible for signed-in users. Keys match the
// backend catalogue in av-bridge-cloud/internal/portalauth/permissions.go
// (and its portal mirror in src/lib/permissions.ts). Roles authored on the
// /roles page pick from that same list, so a custom role like "DSO" with
// only view.dashboard sees Monitor items but not Users, Roles, etc.
interface NavItem {
  href: string;
  label: string;
  icon: React.ComponentType<{ className?: string }>;
  badgeKey?: "alerts_open";
  vendorOnly?: boolean;
  adminOnly?: boolean;
  requires?: string;
  matchExact?: boolean; // pathname must equal href (used only for "/")
}

interface NavSection {
  title: string;
  items: NavItem[];
  vendorOnly?: boolean;
}

// Overview + Map live outside SECTIONS — the two landing surfaces sit
// side-by-side at the very top of the sidebar, above Places, so whichever
// one the user has set as their default is one click from the other.
// Ungated: hiding them would leave a permission-limited user with no
// visible home; the pages themselves render a helpful empty state if
// the role has no other reads.
// Overview href carries ?force=1 so users whose default landing page
// is Map can still click Overview mid-session without immediately
// getting bounced back to /map. The Overview page reads ?force to
// short-circuit its landing_page redirect. matchExact still compares
// only the pathname, so the active state stays correct.
const OVERVIEW_ITEM: NavItem = {
  href: "/?force=1",
  label: "Overview",
  icon: LayoutDashboard,
  matchExact: true,
};
// Dashboards sit with the landing surfaces too: a user's own view of the
// estate, one click from Overview and Map.
const DASHBOARDS_ITEM: NavItem = {
  href: "/dashboards",
  label: "Dashboards",
  icon: LayoutGrid,
  requires: "view.dashboard",
};
const ROADMAP_ITEM: NavItem = {
  href: "/roadmap",
  label: "Roadmap",
  icon: Signpost,
};
const MAP_ITEM: NavItem = {
  href: "/map",
  label: "Map",
  icon: MapIcon,
  matchExact: true,
};

const SECTIONS: NavSection[] = [
  {
    title: "Monitor",
    items: [
      { href: "/alerts", label: "Alerts", icon: Bell, badgeKey: "alerts_open", requires: "view.dashboard" },
      { href: "/collectors", label: "Collectors", icon: Server, requires: "view.dashboard" },
      { href: "/devices", label: "Devices", icon: Radio, requires: "view.dashboard" },
      { href: "/adapters", label: "Adapters", icon: Puzzle, requires: "view.dashboard" },
      { href: "/reports", label: "Reports", icon: BarChart3, requires: "view.reports" },
      { href: "/firmware", label: "Firmware", icon: Cpu, requires: "view.firmware" },
      { href: "/audit", label: "Activity", icon: History, requires: "view.audit" },
    ],
  },
  {
    title: "Manage",
    items: [
      { href: "/locations", label: "Locations", icon: MapPin, requires: "hierarchy.crud" },
      { href: "/room-tags", label: "Room tags", icon: Tags, requires: "hierarchy.crud" },
      { href: "/assets", label: "Assets", icon: Boxes, requires: "view.assets" },
      { href: "/nightly/schedule", label: "Room Readiness", icon: Moon, requires: "nightly.view" },
      { href: "/users", label: "Users", icon: Users, requires: "view.users" },
      { href: "/roles", label: "Roles", icon: KeyRound, requires: "role.crud" },
      { href: "/sign-in-mappings", label: "Sign-in mappings", icon: ShieldCheck, requires: "role_mapping.manage" },
      { href: "/integrations", label: "Integrations", icon: Plug, requires: "view.dashboard" },
      { href: "/adapter-library", label: "Adapter library", icon: Library, requires: "view.dashboard" },
      { href: "/notifications", label: "Notifications", icon: Bell, requires: "view.notifications" },
      { href: "/data-requests", label: "Data requests", icon: ShieldCheck, requires: "privacy.manage" },
      { href: "/settings/api-tokens", label: "API tokens", icon: Key, requires: "api_token.view" },
      { href: "/settings/branding", label: "Branding", icon: Palette, adminOnly: true },
    ],
  },
  {
    title: "Vendor",
    vendorOnly: true,
    items: [
      { href: "/customers", label: "Customers", icon: Building2 },
      { href: "/helpdesk", label: "Helpdesk", icon: ShieldCheck },
      { href: "/helpdesk/users", label: "Helpdesk users", icon: Users },
    ],
  },
  {
    title: "System",
    items: [
      { href: "/health", label: "Health", icon: HeartPulse },
      { href: "/downloads", label: "Downloads", icon: DownloadIcon },
    ],
  },
];

// Per-section collapsed state persists in localStorage so a user's layout
// preferences survive a reload. `undefined` (or missing key) means "open" —
// only explicit `false` collapses a section.
const SECTION_STATE_KEY = "sidebar.sections.open";

function useSectionOpenState() {
  const [state, setState] = useState<Record<string, boolean>>({});
  const [hydrated, setHydrated] = useState(false);

  useEffect(() => {
    try {
      const raw = localStorage.getItem(SECTION_STATE_KEY);
      if (raw) setState(JSON.parse(raw));
    } catch {}
    setHydrated(true);
  }, []);

  useEffect(() => {
    if (!hydrated) return;
    try {
      localStorage.setItem(SECTION_STATE_KEY, JSON.stringify(state));
    } catch {}
  }, [state, hydrated]);

  const isOpen = (key: string) => state[key] !== false;
  const toggle = (key: string) =>
    setState((prev) => ({ ...prev, [key]: prev[key] === false ? true : false }));

  return { isOpen, toggle };
}

export function Sidebar() {
  const pathname = usePathname();
  const session = useSession();
  const { branding } = useBranding();
  const isVendor = !!session.user?.is_vendor;
  // Vendor is treated as admin-equivalent for UI gating — the backend
  // vendor-bypass makes every permission check pass anyway, so hiding
  // admin links from vendor would just hurt their workflow.
  const canManageBranding = hasPermission(session.user, "branding.update") || isVendor;
  const { isOpen, toggle } = useSectionOpenState();

  // Poll the alerts summary so the sidebar Alerts item can show a live
  // count. Polls every 15s (matches the alerts page cadence) — sidebar is
  // shared across every page so this is the one place the badge lives.
  const summary = usePolling<AlertsSummary>(
    (signal) => api.alertsSummary(signal),
    15_000
  );
  const badges: Record<string, number> = {
    alerts_open: summary.data?.open ?? 0,
  };
  const criticalOpen = summary.data?.critical_open ?? 0;
  const canSeeAlerts = isVendor || hasPermission(session.user, "view.dashboard");

  // Phones: the sidebar is a drawer behind a menu button in a slim top
  // bar. It closes when a link inside it is chosen (including Places
  // links that only change the query string), on Escape, or on the scrim.
  const [drawerOpen, setDrawerOpen] = useState(false);
  const menuButtonRef = useRef<HTMLButtonElement>(null);
  const closeButtonRef = useRef<HTMLButtonElement>(null);
  useEffect(() => setDrawerOpen(false), [pathname]);
  useEffect(() => {
    if (!drawerOpen) return;
    const onKey = (e: KeyboardEvent) => {
      if (e.key === "Escape") setDrawerOpen(false);
    };
    window.addEventListener("keydown", onKey);
    const prevOverflow = document.body.style.overflow;
    document.body.style.overflow = "hidden";
    closeButtonRef.current?.focus();
    const menuButton = menuButtonRef.current;
    return () => {
      window.removeEventListener("keydown", onKey);
      document.body.style.overflow = prevOverflow;
      menuButton?.focus();
    };
  }, [drawerOpen]);

  const brand = (
    <div className="flex items-center gap-2.5 min-w-0">
      {branding.logo_data_url ? (
        <img
          src={branding.logo_data_url}
          alt=""
          className="h-8 w-8 rounded-md object-contain bg-white/5 p-0.5"
        />
      ) : (
        // eslint-disable-next-line @next/next/no-img-element
        <img src="/marcus-ring.png" alt="" className="h-8 w-8 object-contain" />
      )}
      <div className="min-w-0">
        <div className="font-semibold text-sm leading-tight truncate">
          {branding.display_name || PRODUCT_NAME}
        </div>
        <div className="text-xs text-sidebar-foreground/50 leading-tight">
          AV Monitoring
        </div>
      </div>
    </div>
  );

  const contents = (
    <>
      <nav className="flex-1 overflow-y-auto px-3 pb-2 scrollbar-thin">
        <div className="pt-1 space-y-0.5">
          {/* Active state compares against the pathname only — the
              Overview href carries ?force=1 but the URL bar just shows
              "/", so a naive href-equality check would never highlight. */}
          <NavLink
            item={OVERVIEW_ITEM}
            active={pathname === "/"}
            badge={0}
            criticalOpen={criticalOpen}
          />
          <NavLink
            item={MAP_ITEM}
            active={pathname === "/map"}
            badge={0}
            criticalOpen={criticalOpen}
          />
          {(isVendor || hasPermission(session.user, "view.dashboard")) && (
            <NavLink
              item={DASHBOARDS_ITEM}
              active={pathname === "/dashboards"}
              badge={0}
              criticalOpen={criticalOpen}
            />
          )}
          <NavLink
            item={ROADMAP_ITEM}
            active={pathname === "/roadmap"}
            badge={0}
            criticalOpen={criticalOpen}
          />
        </div>

        <div className="pt-3">
          <SectionHeader
            title="Places"
            open={isOpen("Places")}
            onToggle={() => toggle("Places")}
          />
          {isOpen("Places") && (
            <div className="pr-1">
              <LocationNav />
            </div>
          )}
        </div>

        <div className="my-3 border-t border-white/5" role="separator" />

        {SECTIONS.filter((s) => !s.vendorOnly || isVendor).map((section) => {
          const open = isOpen(section.title);
          return (
            <div key={section.title} className="pt-3">
              <SectionHeader
                title={section.title}
                open={open}
                onToggle={() => toggle(section.title)}
              />
              {open && (
                <div className="space-y-0.5">
                  {section.items
                    .filter((it) => !it.vendorOnly || isVendor)
                    .filter((it) => !it.adminOnly || canManageBranding)
                    .filter((it) => !it.requires || isVendor || hasPermission(session.user, it.requires))
                    .map((item) => {
                      const active = item.matchExact
                        ? pathname === item.href
                        : pathname.startsWith(item.href);
                      const badge = item.badgeKey ? badges[item.badgeKey] : 0;
                      return (
                        <NavLink
                          key={item.href}
                          item={item}
                          active={active}
                          badge={badge}
                          criticalOpen={criticalOpen}
                        />
                      );
                    })}
                </div>
              )}
            </div>
          );
        })}
      </nav>

      {!isProductionEnv() && (
        <div className="px-5 py-4 border-t border-white/5 text-xs text-sidebar-foreground/50">
          <EnvironmentBadge />
        </div>
      )}
    </>
  );

  const iconButton =
    "inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-md hover:bg-white/10 focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-white/50";

  return (
    <>
      <aside className="hidden md:flex md:w-64 lg:w-72 flex-col bg-sidebar text-sidebar-foreground border-r border-white/5">
        <div className="px-5 py-6">{brand}</div>
        {contents}
      </aside>

      {/* Phone top bar. AppShell sets --topbar-h to its height. */}
      <div className="md:hidden fixed inset-x-0 top-0 z-30 flex h-14 items-center gap-2 border-b border-white/5 bg-sidebar px-2 text-sidebar-foreground">
        <button
          ref={menuButtonRef}
          type="button"
          onClick={() => setDrawerOpen(true)}
          aria-label="Open menu"
          aria-expanded={drawerOpen}
          aria-controls="mobile-nav"
          className={iconButton}
        >
          <Menu aria-hidden="true" className="h-5 w-5" />
        </button>
        {brand}
        <span className="ml-auto" />
        {canSeeAlerts && (
          <Link
            href="/alerts"
            aria-label={`Alerts: ${badges.alerts_open} open`}
            className={cn(iconButton, "relative")}
          >
            <Bell aria-hidden="true" className="h-5 w-5" />
            {badges.alerts_open > 0 && (
              <span
                aria-hidden="true"
                className={cn(
                  "absolute right-1 top-1 inline-flex h-5 min-w-5 items-center justify-center rounded-full px-1 text-[11px] font-semibold",
                  criticalOpen > 0 ? "bg-red-500 text-white" : "bg-white/20 text-white"
                )}
              >
                {badges.alerts_open > 99 ? "99+" : badges.alerts_open}
              </span>
            )}
          </Link>
        )}
        <UserMenu compact />
      </div>

      {drawerOpen && (
        <div className="md:hidden fixed inset-0 z-50" role="dialog" aria-modal="true" aria-label="Menu">
          <div
            className="absolute inset-0 bg-black/60 animate-in fade-in duration-200 motion-reduce:animate-none"
            onClick={() => setDrawerOpen(false)}
            aria-hidden="true"
          />
          <aside
            id="mobile-nav"
            className="relative flex h-dvh w-72 max-w-[85vw] flex-col bg-sidebar text-sidebar-foreground shadow-xl animate-in slide-in-from-left duration-200 motion-reduce:animate-none"
            onClick={(e) => {
              if ((e.target as Element).closest("a")) setDrawerOpen(false);
            }}
          >
            <div className="flex items-center justify-between gap-2 py-3 pl-5 pr-2">
              {brand}
              <button
                ref={closeButtonRef}
                type="button"
                onClick={() => setDrawerOpen(false)}
                aria-label="Close menu"
                className={iconButton}
              >
                <X aria-hidden="true" className="h-5 w-5" />
              </button>
            </div>
            {contents}
          </aside>
        </div>
      )}
    </>
  );
}

function NavLink({
  item,
  active,
  badge,
  criticalOpen,
}: {
  item: NavItem;
  active: boolean;
  badge: number;
  criticalOpen: number;
}) {
  const Icon = item.icon;
  return (
    <Link
      href={item.href}
      className={cn(
        "flex items-center gap-3 rounded-md px-3 py-2 coarse:py-3 text-sm transition-colors",
        active
          ? "bg-white/10 text-white"
          : "text-sidebar-foreground/70 hover:bg-white/5 hover:text-white"
      )}
    >
      <Icon className="h-4 w-4" />
      <span className="flex-1">{item.label}</span>
      {badge > 0 && (
        <span
          className={cn(
            "inline-flex h-5 min-w-5 items-center justify-center rounded-full px-1.5 text-[10px] font-semibold",
            item.badgeKey === "alerts_open" && criticalOpen > 0
              ? "bg-red-500 text-white"
              : "bg-white/15 text-white"
          )}
          aria-label={`${badge} ${item.label.toLowerCase()}`}
        >
          {badge}
        </span>
      )}
    </Link>
  );
}

function SectionHeader({
  title,
  open,
  onToggle,
}: {
  title: string;
  open: boolean;
  onToggle: () => void;
}) {
  return (
    <button
      type="button"
      onClick={onToggle}
      aria-expanded={open}
      className="group flex w-full items-center gap-1 rounded px-3 pb-1 coarse:py-2 text-[10px] font-semibold uppercase tracking-wider text-sidebar-foreground/40 hover:text-sidebar-foreground/70"
    >
      <ChevronRight
        className={cn(
          "h-3 w-3 transition-transform",
          open && "rotate-90"
        )}
      />
      <span>{title}</span>
    </button>
  );
}

// EnvironmentBadge shows which deploy the operator is looking at. Baked in
// at build time via NEXT_PUBLIC_AV_BRIDGE_ENV so it's stamped per-env in
// terraform rather than sniffed at runtime. Unset falls back to "local"
// so a plain `npm run dev` still gets a sensible label.
function EnvironmentBadge() {
  if (isProductionEnv()) return null;
  const raw = (process.env.NEXT_PUBLIC_AV_BRIDGE_ENV ?? "local").toLowerCase();
  const tone =
    raw === "uat" || raw === "staging"
      ? { chip: "bg-amber-500/15 text-amber-300 ring-amber-500/30", dot: "bg-amber-400" }
      : { chip: "bg-white/5 text-slate-300 ring-white/10", dot: "bg-slate-400" };
  return (
    <div className="flex items-center gap-2">
      <ActivityIcon className="h-3.5 w-3.5" />
      <span
        className={cn(
          "inline-flex items-center gap-1.5 rounded-full px-2 py-0.5 text-[10px] font-semibold uppercase tracking-wider ring-1",
          tone.chip
        )}
        aria-label={`Environment: ${raw}`}
      >
        <span className={cn("h-1.5 w-1.5 rounded-full", tone.dot)} aria-hidden="true" />
        {raw}
      </span>
    </div>
  );
}
