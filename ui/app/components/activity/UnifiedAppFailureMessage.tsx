import type { EngineExecutionEventEntry } from "~/lib/api";

/** Renders the canonical receipt failure explanation without requesting retired per-app failure endpoints. */
export function UnifiedAppFailureMessage({ fallback }: { event?: EngineExecutionEventEntry; fallback: string }) {
  return <p className="mt-1 whitespace-pre-wrap break-words [overflow-wrap:anywhere]">{fallback}</p>;
}
