import { useEffect, useState } from "react";
import { api } from "~/lib/api";
import { unifiedAppOperations, type UnifiedAppContract } from "~/lib/unified-app-io";

/** Builds a stable dependency key that keeps undefined distinct from an explicit empty export list. */
export function publicExportsKey(publicExports?: string[]): string {
  // Distinguish absent manifests from Manifest v2 apps with zero exports so hooks reload when authority changes.
  if (publicExports === undefined) return "\x01unset";
  return publicExports.join("\0");
}

/** Loads and tracks public Unified App operation contracts with abort safety and explicit retry state. */
export function usePublicOperations({
  appID,
  publicExports,
  followActiveTraffic = false,
  controlledOperation,
  fallbackErrorMessage,
}: {
  appID: string;
  publicExports?: string[];
  followActiveTraffic?: boolean;
  controlledOperation?: string;
  fallbackErrorMessage: string;
}) {
  const [contracts, setContracts] = useState<UnifiedAppContract[]>([]);
  const [selectedOperation, setSelectedOperation] = useState(controlledOperation ?? "");
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [attempt, setAttempt] = useState(0);
  const exportKey = publicExportsKey(publicExports);

  // Keep local selection synchronized whenever a parent form controls the active operation.
  useEffect(() => {
    // Only overwrite local state when the caller explicitly supplies a controlled value.
    if (controlledOperation !== undefined) setSelectedOperation(controlledOperation);
  }, [controlledOperation]);

  // Abort and discard stale responses when switching versions, exports, or unmounting.
  useEffect(() => {
    const controller = new AbortController();
    setLoading(true);
    setContracts([]);
    setError("");
    /** Reads the authoritative public OpenAPI catalog for either the pinned version or active traffic target. */
    async function load() {
      try {
        let targetID = appID;
        // Schedules always validate against the serving version even when opened from a retained version URL.
        if (followActiveTraffic) {
          const target = await api.appConfig.traffic(appID);
          // A family without active traffic cannot supply an authoritative input contract.
          if (!target.active_app_id) throw new Error("No active app version. Activate a version to validate input.");
          targetID = target.active_app_id;
        }
        // Fetch the full public contract catalog so multi-operation Manifest v2 exports remain selectable.
        const document = await api.appConfig.openAPI(targetID, "", controller.signal);
        const list = unifiedAppOperations(document, publicExports);
        // A late response must never overwrite a newer version's or draft's contract.
        if (!controller.signal.aborted) {
          setContracts(list);
          setSelectedOperation((current) => list.some((item) => item.operation === current) ? current : list[0].operation);
        }
      } catch (cause) {
        // Navigation cancellation is not a user-visible contract failure.
        if (!controller.signal.aborted) setError(cause instanceof Error ? cause.message : fallbackErrorMessage);
      } finally {
        // Cleanup owns the terminal transition after navigation or unmount.
        if (!controller.signal.aborted) setLoading(false);
      }
    }
    void load();
    return () => controller.abort();
  }, [appID, attempt, exportKey, followActiveTraffic, fallbackErrorMessage]);

  const activeContract = contracts.find((item) => item.operation === selectedOperation) ?? contracts[0] ?? null;

  /** Triggers an explicit metadata reload without altering the selected app or input draft. */
  function reload() {
    setAttempt((value) => value + 1);
  }

  return {
    contracts,
    activeContract,
    selectedOperation,
    setSelectedOperation,
    loading,
    error,
    reload,
  };
}
