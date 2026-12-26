import { useCallback, useEffect, useState } from "react";
import { api, type DiscoverySnapshot } from "~/lib/api";
import { useToast } from "~/components/Toast";
import { useCurrentActorAccess } from "~/components/access/CurrentActorAccess";
import { hasWorkspacePermission } from "~/lib/current-actor-access";
import { cancelDiscoveryAction } from "~/lib/extraction-wizard-protocol";

export const DISCOVERY_SESSIONS_CHANGED_EVENT = "fused:discovery-sessions-changed";

// notifyDiscoverySessionsChanged signals notification surfaces to reload active discovery runs immediately.
export function notifyDiscoverySessionsChanged(): void {
  // Skip dispatching during SSR or Node-based component tests without a browser window.
  if (typeof window === "undefined") return;
  window.dispatchEvent(new Event(DISCOVERY_SESSIONS_CHANGED_EVENT));
}

// useActiveDiscoverySessions loads resumable discovery runs for authorized actors and supports cancelling them.
export function useActiveDiscoverySessions(enabled = true) {
  const toast = useToast();
  const { access, loading: accessLoading, failed: accessFailed } = useCurrentActorAccess();
  const canReadImports = hasWorkspacePermission(access, "catalogue.read");
  const canManageImports = hasWorkspacePermission(access, "catalogue.import");
  // Wait for authorization to settle before issuing /integrations/sessions/active to avoid denied flashes.
  const shouldLoad = enabled && !accessLoading && !accessFailed && canReadImports;
  const [sessions, setSessions] = useState<DiscoverySnapshot[]>([]);
  const [loading, setLoading] = useState(false);

  // refresh fetches only active resumable discovery snapshots from the Engine proxy.
  const refresh = useCallback(() => {
    // Do not query discovery runs when the actor lacks catalogue.read or access is still loading.
    if (!shouldLoad) return Promise.resolve();
    setLoading(true);
    return api.integrations
      .getActiveDiscoverySessions()
      .then((loaded) => setSessions(loaded || []))
      .catch((error) => console.error("Failed to load active discovery runs:", error))
      .finally(() => setLoading(false));
  }, [shouldLoad]);

  // Initial load and event-driven refreshes keep the bell badge synchronized with the Services wizard.
  useEffect(() => {
    // Leave sessions empty when unauthorized or disabled.
    if (!shouldLoad) {
      setSessions([]);
      return;
    }
    void refresh();
    const handleChanged = () => {
      void refresh();
    };
    // Subscribe only in browser environments where window events exist.
    if (typeof window !== "undefined") {
      window.addEventListener(DISCOVERY_SESSIONS_CHANGED_EVENT, handleChanged);
      return () => window.removeEventListener(DISCOVERY_SESSIONS_CHANGED_EVENT, handleChanged);
    }
  }, [shouldLoad, refresh]);

  // cancelSession issues the revision-bound cancel action and refreshes all listeners.
  const cancelSession = useCallback(async (session: DiscoverySnapshot) => {
    const confirmed = await toast.confirm("Cancel this service discovery run?");
    // Abort without mutating state when the user dismisses the confirmation dialog.
    if (!confirmed) return;
    try {
      await api.integrations.actOnDiscovery(session.session_id, cancelDiscoveryAction(session));
      await refresh();
      notifyDiscoverySessionsChanged();
      toast.success("Discovery run cancelled.");
    } catch (error) {
      toast.error(error instanceof Error ? error.message : "Failed to cancel discovery run");
    }
  }, [toast, refresh]);

  return { sessions, loading, refresh, cancelSession, canReadImports, canManageImports };
}
