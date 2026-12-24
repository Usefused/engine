import { api, type ActivatedService } from "./api";
import { readAllBoundedPages } from "./bounded-pages";
import { normalizeWebhookRegistration, webhookConfiguration, type WebhookCatalogueItem, type WebhookDraft } from "./webhook-discovery-contract";
import type { AppPlanResponse } from "./app-builder-contract";

export const WEBHOOK_REGISTRATIONS_QUERY = `query WorkspaceWebhookPage($limit: Int, $offset: Int, $serviceId: String, $search: String) {
  workspaceWebhookPage(limit: $limit, offset: $offset, service_id: $serviceId, search: $search) {
    total
    items {
      id service_id service_name service_ref label slug delivery_mode signature created_at lifecycle_mode
      subscriptions { active pending rotating renew_failed reconnect_required draining next_renew_at last_error_code }
    }
  }
}`;

/** Reads authorized services that declare webhook events using Engine's server-side has_webhooks filter. */
export async function webhookServices(): Promise<ActivatedService[]> {
  return readAllBoundedPages(async (limit, offset) => {
    const page = await api.workspace.getServicesPage(limit, offset, undefined, undefined, true);
    return { items: page.data, total: page.total };
  }, 100, 100);
}

export interface WebhookPage { items: WebhookCatalogueItem[]; total: number }

/** Fetches exactly one filtered registration page; neither catalogue discovery nor per-service requests are needed. */
export async function webhookListings(filters: { limit: number; offset: number; serviceId?: string; search?: string }, signal?: AbortSignal): Promise<WebhookPage> {
  const deadline = AbortSignal.timeout(15_000);
  // Navigation cancels the underlying fetch while the deadline also bounds an unresponsive Engine.
  const requestSignal = signal ? AbortSignal.any([signal, deadline]) : deadline;
  try {
    requestSignal.throwIfAborted();
    const data = await api.mcpGraphql<{ workspaceWebhookPage: WebhookPage }>(
      WEBHOOK_REGISTRATIONS_QUERY, filters, { signal: requestSignal }
    );
    const page = data.workspaceWebhookPage;
    // Normalize each row so older responses without lifecycle_mode or subscriptions retain safe defaults.
    const items = Array.isArray(page.items) ? page.items.map((item) => normalizeWebhookRegistration(item)) : [];
    return { ...page, items };
  } catch (error) {
    // Navigation aborts stay silent at the route; timeouts provide an actionable retry state.
    if (deadline.aborted) throw new Error("Loading webhook URLs timed out. Refresh to try again.");
    throw error;
  }
}

/** Loads all authorized service registrations belonging to one exact webhook attachment label. */
export async function webhookAttachmentRegistrations(label: string, signal?: AbortSignal): Promise<WebhookCatalogueItem[]> {
  const trimmed = label.trim();
  // Blank attachments have no persisted registration bundle to inspect.
  if (!trimmed) return [];
  const items = await readAllBoundedPages(async (limit, offset) => {
    const page = await webhookListings({ limit, offset, search: trimmed }, signal);
    return { items: page.items, total: page.total };
  }, 100, 10);
  // Server search is substring-based; exact label matching isolates the attached bundle's registered services.
  return items.filter((item) => item.label === trimmed);
}

/** Creates only a review receipt; provider ingress changes solely after the user presses Create webhook. */
export async function planWebhook(draft: WebhookDraft, ownerTeam: string): Promise<AppPlanResponse> {
  const config = webhookConfiguration(draft);
  const digest = await crypto.subtle.digest("SHA-256", new TextEncoder().encode(JSON.stringify(config)));
  const source_hash = `sha256:${Array.from(new Uint8Array(digest), (byte) => byte.toString(16).padStart(2, "0")).join("")}`;
  const plan = await api.appConfig.plan<AppPlanResponse>("webhook", { config_key: `webhook:${config.name}`, config, source_hash, owner_team: ownerTeam });
  // This creation flow must never replace an existing bundle and prune its other registered services.
  if (plan.summary.create_webhook !== true) throw new Error("That webhook name already exists. Choose a different name to create a new receiving URL.");
  return plan;
}

/** Applies the reviewed hash once and returns the receiving identities confirmed by Engine. */
export async function createWebhook(plan: AppPlanResponse): Promise<{ registrations?: { slug: string }[] }> {
  return api.appConfig.apply("webhook", { plan_id: plan.plan_id, source_hash: plan.source_hash });
}
