import { hasAnyAppPermission } from "~/lib/current-actor-access";
import { useState, type ComponentType } from "react";
import { Link, useLocation, useNavigate } from "@remix-run/react";
import { Logo } from "~/components/Logo";
import { Layers, Boxes, KeyRound, ShieldCheck, Activity, Settings, LogOut, ChevronLeft, ChevronRight, Menu, X, LogIn, PlusCircle, Webhook } from "lucide-react";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasAnyPermission, hasWorkspacePermission, type CurrentActorAccess } from "~/lib/current-actor-access";
import { workspaceActivityTabs } from "~/lib/activity-access";

interface IntegrationsSidebarProps {
  isAuth: boolean;
  handleSignOut: () => void;
}

type SidebarIcon = ComponentType<{ className?: string }>;

type SidebarItem = {
  to: string;
  label: string;
  Icon: SidebarIcon;
  // Default active-matching is a pathname prefix check. Adapter detail routes
  // use a custom matcher so the shared Apps destination stays active.
  end?: boolean;
  isActive?: (pathname: string, search: URLSearchParams) => boolean;
  visible?: (access: CurrentActorAccess | null) => boolean;
};

const PUBLIC_NAV_ITEMS: SidebarItem[] = [
  {
    to: "/integrations",
    label: "Integrations",
    Icon: Layers,
    // Services, Bridge installations, and registered agents share the integration source destination.
    isActive: (pathname, search) => (pathname === "/integrations" && search.get("tab") !== "analytics") || pathname === "/integrations/agents" || pathname === "/integrations/bridges" || pathname.startsWith("/integrations/bridges/"),
  },
];

const AUTH_NAV_ITEMS: SidebarItem[] = [
  {
    to: "/integrations/sdks",
    label: "Apps",
    Icon: Boxes,
    // Transport-specific detail routes still belong to the single Apps navigation destination.
    isActive: (pathname) => pathname.startsWith("/integrations/sdks") || pathname.startsWith("/integrations/mcp") || pathname.startsWith("/integrations/unified-apps"),
    // Builders may create a permitted type before they have any app to read.
    // Template readers reach their catalogue through Unified Apps even without app ownership.
    visible: (access) => hasAnyAppPermission(access, "read") || hasWorkspacePermission(access, "catalogue.read") || ["sdk", "mcp", "api", "unified_app"].some((kind) => hasWorkspacePermission(access, `app.${kind}.create`)),
  },
  {
    to: "/integrations/webhooks",
    label: "Webhooks",
    Icon: Webhook,
    // Existing service readers can discover URLs; creators can start before they have any registrations.
    visible: (access) => hasAnyPermission(access, "service.read") || hasWorkspacePermission(access, "app.webhook.create"),
  },
  {
    to: "/integrations/buckets",
    label: "Bucket",
    Icon: KeyRound,
    visible: (access) => hasAnyPermission(access, "bucket.read"),
  },
  {
    to: "/integrations/access/people",
    label: "Access",
    Icon: ShieldCheck,
    isActive: (pathname) => pathname.startsWith("/integrations/access"),
    // Every signed-in person can review their own app authorizations.
  },
  {
    to: "/integrations/activity",
    label: "Activity",
    Icon: Activity,
    visible: (access) => workspaceActivityTabs(access).length > 0,
  },
  {
    to: "/integrations/settings", label: "Settings", Icon: Settings,
    // Access administrators must still reach OAuth settings without account or billing authority.
    visible: (access) => hasWorkspacePermission(access, "account.read") || hasWorkspacePermission(access, "access.read"),
  },
];

/** Choose a reachable landing page for each section without broadening its data permissions. */
function sidebarDestination(item: SidebarItem, access: CurrentActorAccess | null): SidebarItem {
  // Personal authorizations remain available when people and team administration is denied.
  if (item.label === "Access" && !hasWorkspacePermission(access, "access.read")) {
    return { ...item, to: "/integrations/access/authorized-apps" };
  }
  // Access-only administrators enter advanced settings without hitting account-only data loaders.
  if (item.label === "Settings" && !hasWorkspacePermission(access, "account.read")) {
    return { ...item, to: "/integrations/settings/advanced", isActive: /** Keep all advanced settings within Settings. */ (pathname) => pathname.startsWith("/integrations/settings") };
  }
  return item;
}

/** Expose authenticated destinations according to their own read capabilities. */
export function sidebarItems(isAuth: boolean, access: CurrentActorAccess | null): SidebarItem[] {
  // Public visitors cannot discover personal or workspace administration destinations.
  if (!isAuth) return PUBLIC_NAV_ITEMS;
  return [...PUBLIC_NAV_ITEMS, ...AUTH_NAV_ITEMS
    // Ungated entries contain personal views; restricted entries require their explicit capability.
    .filter(/** Apply each destination's visibility policy. */ (item) => item.visible?.(access) ?? true)
    .map(/** Resolve the permitted landing page for this actor. */ (item) => sidebarDestination(item, access))];
}

function isItemActive(item: SidebarItem, pathname: string, search: URLSearchParams): boolean {
  if (item.isActive) return item.isActive(pathname, search);
  const itemPath = item.to.split("?")[0];
  return item.end ? pathname === itemPath : pathname.startsWith(itemPath);
}

function navClassName(isCollapsed: boolean, isActive: boolean): string {
  const activeClass = isActive
    ? "bg-[var(--brand-violet-tint)] text-[var(--brand-violet)] shadow-sm"
    : "text-slate-600 hover:text-slate-900 hover:bg-slate-100";
  const collapsedClass = isCollapsed ? "justify-center px-2" : "";
  return `flex items-center gap-3 px-3 py-2.5 rounded-lg text-sm font-semibold transition-colors duration-200 ${activeClass} ${collapsedClass}`;
}

/** Keeps app navigation available to readers and creators while preserving typed action gates. */
export function IntegrationsSidebar({ isAuth, handleSignOut }: IntegrationsSidebarProps) {
  const navigate = useNavigate();
  const [isCollapsed, setIsCollapsed] = useState(false);
  const [isMobileOpen, setIsMobileOpen] = useState(false);
  const { access } = useCurrentActorAccess();

  const closeMobile = () => setIsMobileOpen(false);
  const signIn = () => navigate("/login");
  const signOutFromMobile = () => {
    closeMobile();
    handleSignOut();
  };

  return (
    <>
      <MobileHeader onOpen={() => setIsMobileOpen(true)} />
      <MobileBackdrop isOpen={isMobileOpen} onClose={closeMobile} />
      <MobileDrawer isOpen={isMobileOpen} isAuth={isAuth} access={access} onClose={closeMobile} onSignIn={signIn} onSignOut={signOutFromMobile} />
      <DesktopSidebar isAuth={isAuth} access={access} isCollapsed={isCollapsed} onCollapse={() => setIsCollapsed(true)} onExpand={() => setIsCollapsed(false)} onSignIn={signIn} onSignOut={handleSignOut} />
    </>
  );
}

function MobileHeader({ onOpen }: { onOpen: () => void }) {
  return (
    <header className="lg:hidden flex items-center justify-between px-4 h-14 border-b border-slate-200 bg-white sticky top-0 z-30 w-full shrink-0">
      <div className="flex items-center gap-2">
        <Logo size="sm" logoClassName="w-7 h-7" textClassName="font-extrabold text-slate-900 tracking-tight" />
      </div>
      <button
        data-track="open_mobile_menu"
        aria-label="Open navigation"
        onClick={onOpen}
        className="p-1.5 rounded-lg text-slate-600 hover:bg-slate-100 transition-colors focus:outline-none"
      >
        <Menu className="w-6 h-6" />
      </button>
    </header>
  );
}

function MobileBackdrop({ isOpen, onClose }: { isOpen: boolean; onClose: () => void }) {
  if (!isOpen) return null;
  return (
    <div
      className="fixed inset-0 z-40 bg-slate-900/40 backdrop-blur-sm lg:hidden animate-in fade-in duration-200"
      onClick={onClose}
    />
  );
}

function MobileDrawer({ isOpen, isAuth, access, onClose, onSignIn, onSignOut }: { isOpen: boolean; isAuth: boolean; access: CurrentActorAccess | null; onClose: () => void; onSignIn: () => void; onSignOut: () => void }) {
  const drawerClass = isOpen ? "translate-x-0" : "-translate-x-full";
  return (
    <aside className={`fixed inset-y-0 left-0 z-50 w-64 bg-white border-r border-slate-200 flex flex-col transform transition-transform duration-300 ease-in-out lg:hidden ${drawerClass}`}>
      <MobileDrawerHeader onClose={onClose} />
      <nav className="flex-1 px-4 py-6 space-y-1">
        {sidebarItems(isAuth, access).map((item) => (
          <SidebarNavLink key={item.to} item={item} isCollapsed={false} onClick={onClose} />
        ))}
        {!isAuth && <GenerateButton isCollapsed={false} onClick={onSignIn} />}
      </nav>
      <MobileAuthFooter isAuth={isAuth} onSignIn={onSignIn} onSignOut={onSignOut} />
    </aside>
  );
}

function MobileDrawerHeader({ onClose }: { onClose: () => void }) {
  return (
    <div className="h-14 px-6 border-b border-slate-200 flex items-center justify-between">
      <div className="flex items-center gap-2.5">
        <Logo size="sm" logoClassName="w-7 h-7" textClassName="font-extrabold text-slate-900 tracking-tight" />
      </div>
      <button
        data-track="close_mobile_menu"
        aria-label="Close navigation"
        onClick={onClose}
        className="p-1.5 rounded-lg text-slate-500 hover:bg-slate-100 transition-colors"
      >
        <X className="w-5 h-5" />
      </button>
    </div>
  );
}

// MobileAuthFooter keeps account actions and public policies available inside the drawer.
function MobileAuthFooter({ isAuth, onSignIn, onSignOut }: { isAuth: boolean; onSignIn: () => void; onSignOut: () => void }) {
  return (
    <div className="space-y-3 border-t border-slate-100 p-4">
      <LegalLinks />
      {isAuth ? (
        <SignOutButton isCollapsed={false} onClick={onSignOut} />
      ) : (
        <SignInButton isCollapsed={false} onClick={onSignIn} />
      )}
    </div>
  );
}

/** Renders the collapsible desktop navigation rail pinned to the workspace scroller height. */
function DesktopSidebar({ isAuth, access, isCollapsed, onCollapse, onExpand, onSignIn, onSignOut }: { isAuth: boolean; access: CurrentActorAccess | null; isCollapsed: boolean; onCollapse: () => void; onExpand: () => void; onSignIn: () => void; onSignOut: () => void }) {
  // Collapse the rail to icon width when the user requests more workspace room.
  const widthClass = isCollapsed ? "w-16" : "w-64";
  return (
    <aside className={`hidden lg:flex flex-col border-r border-slate-200 bg-white sticky top-0 h-dvh shrink-0 transition-[width] duration-300 ${widthClass}`}>
      <DesktopHeader isCollapsed={isCollapsed} onCollapse={onCollapse} />
      <DesktopNav isAuth={isAuth} access={access} isCollapsed={isCollapsed} onSignIn={onSignIn} />
      <DesktopFooter isAuth={isAuth} isCollapsed={isCollapsed} onExpand={onExpand} onSignIn={onSignIn} onSignOut={onSignOut} />
    </aside>
  );
}

function DesktopHeader({ isCollapsed, onCollapse }: { isCollapsed: boolean; onCollapse: () => void }) {
  const alignmentClass = isCollapsed ? "justify-center" : "justify-between";
  return (
    <div className={`h-14 border-b border-slate-200 flex items-center px-4 ${alignmentClass}`}>
      <Logo
        size="sm"
        hideText={isCollapsed}
        className="overflow-hidden gap-2.5"
        logoClassName="w-7 h-7 shrink-0"
        textClassName="font-extrabold text-slate-900 tracking-tight animate-in fade-in duration-200"
      />
      {!isCollapsed && (
        <button
          data-track="collapse_sidebar"
          onClick={onCollapse}
          className="p-1 rounded-lg text-slate-400 hover:text-slate-600 hover:bg-slate-100 transition-colors"
        >
          <ChevronLeft className="w-4.5 h-4.5" />
        </button>
      )}
    </div>
  );
}

function DesktopNav({ isAuth, access, isCollapsed, onSignIn }: { isAuth: boolean; access: CurrentActorAccess | null; isCollapsed: boolean; onSignIn: () => void }) {
  return (
    <nav className="flex-1 px-3 py-6 space-y-1">
      {sidebarItems(isAuth, access).map((item) => (
        <SidebarNavLink key={item.to} item={item} isCollapsed={isCollapsed} />
      ))}
      {!isAuth && <GenerateButton isCollapsed={isCollapsed} onClick={onSignIn} />}
    </nav>
  );
}

// DesktopFooter keeps legal links visible without crowding the collapsed icon rail.
function DesktopFooter({ isAuth, isCollapsed, onExpand, onSignIn, onSignOut }: { isAuth: boolean; isCollapsed: boolean; onExpand: () => void; onSignIn: () => void; onSignOut: () => void }) {
  return (
    <div className="p-3 border-t border-slate-100 space-y-1">
      {isCollapsed && <ExpandButton onClick={onExpand} />}
      {/* The collapsed rail stays icon-only because these text links have no unambiguous icon equivalent. */}
      {!isCollapsed && <LegalLinks />}
      {isAuth ? (
        <SignOutButton isCollapsed={isCollapsed} onClick={onSignOut} />
      ) : (
        <SignInButton isCollapsed={isCollapsed} onClick={onSignIn} />
      )}
    </div>
  );
}

// LegalLinks exposes the same public policies before and after workspace authentication.
function LegalLinks() {
  return (
    <nav aria-label="Legal" className="flex items-center gap-2 px-3 pb-1 text-[11px] font-medium text-slate-400">
      <a href="https://usefused.com/legal/privacy-policy" className="transition-colors hover:text-slate-700 hover:underline">Privacy</a>
      <span aria-hidden="true">·</span>
      <a href="https://usefused.com/legal/terms-of-service" className="transition-colors hover:text-slate-700 hover:underline">Terms</a>
    </nav>
  );
}

function SidebarNavLink({ item, isCollapsed, onClick }: { item: SidebarItem; isCollapsed: boolean; onClick?: () => void }) {
  const { Icon } = item;
  const location = useLocation();
  const isActive = isItemActive(item, location.pathname, new URLSearchParams(location.search));
  return (
    <Link to={item.to} className={navClassName(isCollapsed, isActive)} onClick={onClick} title={isCollapsed ? item.label : undefined}>
      <Icon className="w-4 h-4 shrink-0" />
      {!isCollapsed && <span className="animate-in fade-in duration-200">{item.label}</span>}
    </Link>
  );
}

function ExpandButton({ onClick }: { onClick: () => void }) {
  return (
    <button
      data-track="expand_sidebar"
      onClick={onClick}
      className="w-full flex items-center justify-center p-2 rounded-lg text-slate-400 hover:text-slate-600 hover:bg-slate-100 transition-colors cursor-pointer mb-2"
      title="Expand sidebar"
    >
      <ChevronRight className="w-4.5 h-4.5" />
    </button>
  );
}

function GenerateButton({ isCollapsed, onClick }: { isCollapsed: boolean; onClick: () => void }) {
  const collapsedClass = isCollapsed ? "justify-center px-2" : "";
  return (
    <button
      data-track="navigate_generate_sdk_mcp"
      onClick={onClick}
      className={`w-full flex items-center gap-3 px-3 py-2.5 rounded-lg text-sm font-semibold text-slate-600 hover:text-slate-900 hover:bg-slate-100 transition-colors duration-200 cursor-pointer ${collapsedClass}`}
      title={isCollapsed ? "Start building" : undefined}
    >
      <PlusCircle className="w-4 h-4 shrink-0" />
      {!isCollapsed && <span className="animate-in fade-in duration-200">Start building</span>}
    </button>
  );
}

/** Keeps session exit consistent with other neutral actions in the workspace navigation. */
function SignOutButton({ isCollapsed, onClick }: { isCollapsed: boolean; onClick: () => void }) {
  return (
    <AuthButton
      isCollapsed={isCollapsed}
      label="Sign out"
      Icon={LogOut}
      colorClass="text-slate-500 hover:text-slate-950 hover:bg-slate-50"
      dataTrack="sign_out"
      onClick={onClick}
    />
  );
}

/** Keeps sign-in available as a secondary navigation action rather than a competing page CTA. */
function SignInButton({ isCollapsed, onClick }: { isCollapsed: boolean; onClick: () => void }) {
  return (
    <AuthButton
      isCollapsed={isCollapsed}
      label="Sign in"
      Icon={LogIn}
      colorClass="text-slate-500 hover:text-slate-950 hover:bg-slate-50"
      dataTrack="sign_in"
      onClick={onClick}
    />
  );
}

function AuthButton({ isCollapsed, label, Icon, colorClass, dataTrack, onClick }: { isCollapsed: boolean; label: string; Icon: SidebarIcon; colorClass: string; dataTrack: string; onClick: () => void }) {
  const collapsedClass = isCollapsed ? "justify-center p-2" : "gap-3 px-3 py-2.5";
  return (
    <button
      data-track={dataTrack}
      onClick={onClick}
      className={`w-full flex items-center rounded-lg text-sm font-medium transition-colors duration-200 cursor-pointer ${colorClass} ${collapsedClass}`}
      title={isCollapsed ? label : undefined}
    >
      <Icon className="w-4 h-4 shrink-0" />
      {!isCollapsed && <span className="animate-in fade-in duration-200">{label}</span>}
    </button>
  );
}
