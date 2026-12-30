import { FusedAgentProvider } from "~/components/agent/FusedAgentProvider";
import { useEffect, useState } from "react";
import { Outlet, useNavigate, useLocation, useRouteLoaderData } from "@remix-run/react";
import { NotificationBell } from "~/components/notifications/NotificationBell";
import { api } from "~/lib/api";
import { IntegrationsSidebar } from "~/components/layout/IntegrationsSidebar";
import { CurrentActorAccessProvider } from "~/components/access/CurrentActorAccess";
import { loginPathForLocation } from "~/lib/safe-navigation";

// Static authenticated prefixes that take precedence over public provider-shaped service URLs.
const AUTHENTICATED_EXACT_ROUTES = new Set([
  "/integrations/buckets",
  "/integrations/activity",
  "/integrations/sdks",
  "/integrations/settings",
  "/integrations/bridges",
  "/integrations/grants",
]);

const AUTHENTICATED_PREFIX_ROUTES = [
  "/integrations/settings/",
  "/integrations/bridges/",
  "/integrations/grants/",
  "/integrations/unified-apps",
  "/integrations/access/",
];

/** Reports whether pathname belongs to an authenticated workspace section rather than a public service page. */
function isAuthenticatedStaticRoute(pathname: string): boolean {
  // Exact workspace destinations require authentication before checking public provider-slug patterns.
  if (AUTHENTICATED_EXACT_ROUTES.has(pathname)) return true;
  return AUTHENTICATED_PREFIX_ROUTES.some(
    /** Match nested authenticated workspace subroutes by prefix. */
    (prefix) => pathname.startsWith(prefix)
  );
}

// IntegrationsLayout shares dashboard gutters while allowing the app builder to use the available workspace width.
export default function IntegrationsLayout() {
  const navigate = useNavigate();
  const location = useLocation();
  const rootData = useRouteLoaderData<{ isAuth: boolean }>("root");
  const isAuth = rootData?.isAuth ?? false;
  const [signOutError, setSignOutError] = useState("");
  // Reading pages retain a bounded line length across workspace routes.
  const contentWidthClass = "max-w-6xl";

  useEffect(/** Keep relocated workspace routes behind the same sign-in boundary. */ () => {
    const isStaticWorkspace = isAuthenticatedStaticRoute(location.pathname);
    const isPublicRoute = !isStaticWorkspace && (
      // Single-segment provider detail pages are public (e.g. /integrations/stripe)
      /^\/integrations\/[a-zA-Z0-9_-]+$/.test(location.pathname) ||
      // Two-segment provider/slug pages are public (e.g. /integrations/stripe/charges)
      // Authenticated App and workspace prefixes are classified above before provider URLs.
      /^\/integrations\/[a-zA-Z0-9_-]+\/[a-zA-Z0-9_-]+$/.test(location.pathname)
    );
    // /integrations (index) and all authenticated static routes require login.
    if (!isAuth && !isPublicRoute) {
      navigate(loginPathForLocation(location.pathname, location.search), { replace: true });
    }
  }, [navigate, location.pathname, location.search, isAuth]);

  async function handleSignOut() {
    setSignOutError("");
    try {
      const result = await api.auth.logout();
      completeBrowserLogout(result.logout_url);
    } catch (error) {
      try {
        const session = await api.auth.session();
        // A lost response can arrive after Engine already revoked the local
        // session. In that case there is nothing left to retry.
        if (!session.authenticated) {
          window.location.replace("/login");
          return;
        }
        const result = await api.auth.logout();
        completeBrowserLogout(result.logout_url);
      } catch (retryError) {
        console.error("Failed to sign out", error, retryError);
        setSignOutError("Sign out could not be completed. Refresh the page and try again.");
      }
    }
  }

  function completeBrowserLogout(logoutURL?: string) {
    if (logoutURL) {
      // Provider logout must be a top-level navigation so Logto can clear its
      // own host-only session cookie before returning to this Engine.
      window.location.assign(logoutURL);
      return;
    }
    window.location.replace("/login");
  }

  return (
    <CurrentActorAccessProvider isAuth={isAuth}>
      <FusedAgentProvider authenticated={isAuth}>
      {/* Confine absolute descendants to the workspace shell and match the h-dvh scroller height without extra root overflow. */}
      <div data-fused-workspace className="relative min-h-full flex flex-col lg:flex-row bg-[var(--brand-paper)]">
        <IntegrationsSidebar isAuth={isAuth} handleSignOut={handleSignOut} />

        {/* Main content */}
        <main className="flex-1 min-w-0 overflow-y-auto">
          {signOutError && <p role="alert" className="m-4 rounded-md bg-red-50 p-3 text-sm text-red-700">{signOutError}</p>}
          <div className={`${contentWidthClass} mx-auto w-full px-4 pt-3 pb-5 sm:px-6 sm:pt-4 sm:pb-8 lg:px-8`}>
            {/* Back navigation leads the page; global utilities share its row without displacing the title. */}
            <div className="mb-5 flex min-h-8 items-center justify-between gap-4">
              <div id="integrations-back-navigation" className="min-w-0 flex-1 empty:hidden" />
              {/* Workspace utilities remain available on pages without parent navigation. */}
              {isAuth && <div id="integrations-header-actions" className="ml-auto flex items-center justify-end gap-2"><NotificationBell /></div>}
            </div>
            <Outlet />
          </div>
        </main>
        {/* Portaled forms stay outside parent forms while remaining available to workspace page tools. */}
        <div id="fused-workspace-dialogs" className="contents" />
      </div>
    </FusedAgentProvider>
    </CurrentActorAccessProvider>
  );
}
