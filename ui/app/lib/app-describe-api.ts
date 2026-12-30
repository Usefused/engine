import { api } from "./api";
import { decodeUnifiedSource, decodeUnifiedSourceRevision, type UnifiedSourceRevision } from "./unified-app-contract";
import type { AppServicePin, DescribeProgress } from "./app-describe-contract";

/** Drafts or revises source using only the reviewed immutable operation contracts. */
export async function draftAppSource(goal: string, services: Record<string, AppServicePin>, progress: DescribeProgress, source?: string): Promise<string> {
  return decodeUnifiedSource(await requestAppSource(goal, services, progress, source));
}

/** Allows a reviewed app to remain unchanged when the reported problem has no supported source fix. */
export async function reviseAppSource(goal: string, services: Record<string, AppServicePin>, progress: DescribeProgress, source: string): Promise<UnifiedSourceRevision> {
  return decodeUnifiedSourceRevision(await requestAppSource(goal, services, progress, source));
}

/** Shares exact contract selection and request bounds across initial drafting and source review. */
async function requestAppSource(goal: string, services: Record<string, AppServicePin>, progress: DescribeProgress, source?: string): Promise<string> {
  // Bound change requests and source independently before sending either to the drafting service.
  if (!goal.trim() || new TextEncoder().encode(goal).length > 16384) throw new Error("Describe your change in 1 to 16,384 bytes.");
  // Reject empty or oversized TypeScript baselines before invoking Registry drafting.
  if (source !== undefined && (!source.trim() || new TextEncoder().encode(source).length > 128 * 1024)) throw new Error("App source must contain 1 to 128 KiB of TypeScript.");
  const selections = Object.entries(services).flatMap(([service, pin]) => [
    ...pin.operations.map((operation) => ({ service, service_id: pin.service_id, version: pin.version, operation })),
    ...(pin.webhooks ?? []).map((event) => ({ service, service_id: pin.service_id, version: pin.version, event })),
  ]);
  // The Registry drafter sees only exact selected contracts, including inbound payload evidence.
  if (!selections.length || selections.length > 16 || Object.values(services).some((pin) => pin.select_all)) throw new Error("Unified Apps require 1 to 16 specific operations or webhook events.");
  // Distinguish revising reviewed code from creating the first source draft.
  progress(source === undefined ? "Generating TypeScript from your selected operations and events…" : "Revising your app against the selected provider contracts…", "source");
  // Existing creation requests remain compatible with Registry versions that predate source revision.
  const result = source === undefined
    ? await api.graphql<{ draftPromptUnifiedApp: string }>(`query DraftPromptUnifiedApp($q: String!, $selections: String!) {
      draftPromptUnifiedApp(q: $q, selections: $selections)
    }`, { q: goal.trim(), selections: JSON.stringify(selections) })
    : await api.graphql<{ draftPromptUnifiedApp: string }>(`query RevisePromptUnifiedApp($q: String!, $selections: String!, $source: String!) {
      draftPromptUnifiedApp(q: $q, selections: $selections, source: $source)
    }`, { q: goal.trim(), selections: JSON.stringify(selections), source });
  return result.draftPromptUnifiedApp;
}
