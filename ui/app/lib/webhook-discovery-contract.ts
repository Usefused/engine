export type WebhookLifecycleMode = "managed" | "relay" | "manual";

export interface WebhookSubscriptionSummary {
  active: number;
  pending: number;
  rotating: number;
  renew_failed: number;
  reconnect_required: number;
  draining: number;
  next_renew_at?: string | null;
  last_error_code?: string | null;
}

export type WebhookBadgeTone = "emerald" | "amber" | "red" | "slate" | "subtle";

export interface WebhookStatusBadge {
  label: string;
  tone: WebhookBadgeTone;
}

export interface WebhookSubscriptionCountItem {
  key: "active" | "pending" | "rotating" | "renew_failed" | "reconnect_required" | "draining";
  label: string;
  count: number;
  tone: Exclude<WebhookBadgeTone, "subtle">;
}

export interface WebhookRegistration {
  id: string;
  label: string;
  slug: string;
  callback_url: string;
  delivery_mode: "direct" | "managed" | "unknown";
  lifecycle_mode?: WebhookLifecycleMode;
  subscriptions?: WebhookSubscriptionSummary | null;
  signing_secret?: { bucket_id: string; key_name: string } | null;
  signature: "set" | "none";
  created_at: string;
}
export interface WebhookListing extends WebhookRegistration { service_id: string; service_name: string; service_ref?: string }
export type WebhookCatalogueItem = Omit<WebhookListing, "callback_url" | "signing_secret">;
export interface WebhookDraft { name: string; service: string; secret: string }

/** Clamps subscription counts to non-negative integers so malformed payloads never render negative or NaN metrics. */
function parseNonNegativeCount(value: unknown): number {
  // Missing, non-numeric, or negative counts collapse safely to zero.
  if (typeof value !== "number" || !Number.isFinite(value) || value <= 0) return 0;
  return Math.floor(value);
}

/** Normalizes optional status metadata strings so blank whitespace behaves identically to an omitted field. */
function parseOptionalTrimmedString(value: unknown): string | null {
  // Only non-empty strings represent a real renewal timestamp or sanitized error code.
  if (typeof value !== "string") return null;
  const trimmed = value.trim();
  // Blank strings carry no actionable status and must remain hidden in the UI.
  return trimmed ? trimmed : null;
}

/** Resolves a registration's lifecycle mode with backwards-compatible defaults for older Engine responses. */
export function parseWebhookLifecycleMode(mode?: string | null, deliveryMode?: string | null): WebhookLifecycleMode {
  // Preserve explicit Engine-reported lifecycle modes without reinterpreting them.
  if (mode === "managed" || mode === "relay" || mode === "manual") return mode;
  // Legacy responses without lifecycle_mode used delivery_mode="managed" to represent broker relay transport.
  if (deliveryMode === "managed") return "relay";
  return "manual";
}

/** Produces a complete non-secret subscription summary even when optional or partial fields are absent. */
export function parseWebhookSubscriptionSummary(raw?: Partial<WebhookSubscriptionSummary> | null): WebhookSubscriptionSummary {
  // Guard against null or omitted summaries so managed cards always display consistent zero counts.
  const source = raw ?? {};
  return {
    active: parseNonNegativeCount(source.active),
    pending: parseNonNegativeCount(source.pending),
    rotating: parseNonNegativeCount(source.rotating),
    renew_failed: parseNonNegativeCount(source.renew_failed),
    reconnect_required: parseNonNegativeCount(source.reconnect_required),
    draining: parseNonNegativeCount(source.draining),
    next_renew_at: parseOptionalTrimmedString(source.next_renew_at),
    last_error_code: parseOptionalTrimmedString(source.last_error_code),
  };
}

/** Normalizes GraphQL registration rows so list and detail views always receive safe lifecycle defaults. */
export function normalizeWebhookRegistration<T extends Partial<WebhookRegistration>>(
  item: T
): T & { lifecycle_mode: WebhookLifecycleMode; subscriptions: WebhookSubscriptionSummary | null } {
  const lifecycle_mode = parseWebhookLifecycleMode(item.lifecycle_mode, item.delivery_mode);
  // Only managed registrations carry remote subscription lifecycle counts; relay and manual stay null.
  const subscriptions = lifecycle_mode === "managed" ? parseWebhookSubscriptionSummary(item.subscriptions) : null;
  return { ...item, lifecycle_mode, subscriptions };
}

/** Builds compact health badges for a managed webhook registration from its aggregated subscription counts. */
function managedWebhookBadges(summary: WebhookSubscriptionSummary): WebhookStatusBadge[] {
  // A managed webhook is healthy only when at least one subscription is active and no error/reconnect state exists.
  const healthy = summary.active > 0 && summary.renew_failed === 0 && summary.reconnect_required === 0;
  const badges: WebhookStatusBadge[] = [
    { label: `Managed · ${summary.active} active`, tone: healthy ? "emerald" : "slate" },
  ];
  // Surface renewal failures first because missed renewals risk dropping provider events.
  if (summary.renew_failed > 0) badges.push({ label: `${summary.renew_failed} renew failed`, tone: "red" });
  // Highlight paused subscriptions that require a user OAuth reconnect to resume automatically.
  if (summary.reconnect_required > 0) badges.push({ label: `${summary.reconnect_required} reconnect required`, tone: "amber" });
  // Show pending initial registration count neutrally while setup is still in flight.
  if (summary.pending > 0) badges.push({ label: `${summary.pending} pending`, tone: "slate" });
  return badges;
}

/** Computes the compact status pills displayed for one webhook row across managed, relay, and manual modes. */
export function webhookStatusBadges(
  item: Pick<WebhookRegistration, "delivery_mode" | "signature" | "lifecycle_mode" | "subscriptions">
): WebhookStatusBadge[] {
  const mode = parseWebhookLifecycleMode(item.lifecycle_mode, item.delivery_mode);
  // Managed registrations surface remote subscription lifecycle health instead of manual signing-secret cues.
  if (mode === "managed") return managedWebhookBadges(parseWebhookSubscriptionSummary(item.subscriptions));
  // Relay registrations receive events via a broker without duplicating legacy "Managed delivery" labels.
  if (mode === "relay") return [{ label: "Relay", tone: "slate" }];
  // Manual registrations retain their signing-secret presence indicator alongside a subtle mode pill.
  return [
    { label: "Manual", tone: "subtle" },
    { label: item.signature === "set" ? "Signing secret set" : "No signing secret", tone: "slate" },
  ];
}

/** Orders all six managed subscription lifecycle states with semantic tones for the detail summary grid. */
export function webhookSubscriptionCountItems(
  summary?: Partial<WebhookSubscriptionSummary> | null
): WebhookSubscriptionCountItem[] {
  const normalized = parseWebhookSubscriptionSummary(summary);
  return [
    // Active subscriptions use emerald emphasis only once at least one remote subscription is live.
    { key: "active", label: "Active", count: normalized.active, tone: normalized.active > 0 ? "emerald" : "slate" },
    { key: "pending", label: "Pending", count: normalized.pending, tone: "slate" },
    { key: "rotating", label: "Rotating", count: normalized.rotating, tone: "slate" },
    // Renewal failures highlight in red only when non-zero so healthy registrations stay visually calm.
    { key: "renew_failed", label: "Renew Failed", count: normalized.renew_failed, tone: normalized.renew_failed > 0 ? "red" : "slate" },
    // Reconnect-required states highlight in amber only when an OAuth connection needs re-authentication.
    { key: "reconnect_required", label: "Reconnect Required", count: normalized.reconnect_required, tone: normalized.reconnect_required > 0 ? "amber" : "slate" },
    { key: "draining", label: "Draining", count: normalized.draining, tone: "slate" },
  ];
}

/** Formats an optional RFC 3339 renewal timestamp for display while rejecting invalid date strings cleanly. */
export function formatWebhookRenewalTimestamp(value?: string | null, locale?: string, timeZone?: string): string | null {
  const trimmed = parseOptionalTrimmedString(value);
  // Absent renewal timestamps are normal for non-expiring or inactive managed webhooks.
  if (!trimmed) return null;
  const parsed = new Date(trimmed);
  // Unparseable dates must not render "Invalid Date" in the detail card.
  if (Number.isNaN(parsed.getTime())) return null;
  // Pass an explicit timezone only when requested (for deterministic tests); browsers otherwise use local time.
  const options: Intl.DateTimeFormatOptions = timeZone
    ? { dateStyle: "medium", timeStyle: "short", timeZone }
    : { dateStyle: "medium", timeStyle: "short" };
  return new Intl.DateTimeFormat(locale, options).format(parsed);
}

/** Uses the service's canonical identity without inventing a provider when Registry metadata is absent. */
export function webhookServiceTag(service: { service_name: string; service_slug?: string; registry_slug?: string; canonical_ref?: string | null; provider?: { handle: string } | null }): string {
  const reference = [service.canonical_ref, service.service_slug].find((value) => /^@[^/]+\/[^/]+$/.test(value || ""));
  // Cached canonical references remain useful even while the Registry is unavailable.
  if (reference) return reference;
  const slug = service.registry_slug || service.service_slug;
  // Only combine known provider metadata with a bare service slug.
  if (service.provider?.handle && slug && !slug.includes("/")) return `@${service.provider.handle}/${slug}`;
  // Older cached services may have only their display name; preserve that identity honestly.
  return service.service_name;
}

/** Builds the same named desired configuration accepted by the CLI webhook plan endpoint. */
export function webhookConfiguration(draft: WebhookDraft): Record<string, unknown> {
  const name = draft.name.trim(), service = draft.service.trim(), secret = draft.secret.trim();
  // Blank identities must not accidentally target an existing default registration.
  if (!name || !service) throw new Error("Enter a webhook name and choose a service.");
  // Only references may enter desired configuration; never accept the provider's raw signing secret here.
  if (secret && !/^\$\{bucket\.[^{}]+\.secret\.[^{}]+\}$/.test(secret) && !/^\$\{bucket\.secret\.[^{}]+\}$/.test(secret)) throw new Error("Choose a secret reference from the Bucket page, such as ${bucket.default.secret.signing_key}.");
  // Omit callback_base_url so Engine always derives the receiving URL from its configured public URL.
  return { apiVersion: "fused/v1", kind: "webhook", name, services: { [service]: secret ? { secret } : {} } };
}

/** Only direct, fully qualified destinations are offered as provider-ready URLs. */
export function copyableWebhookURL(registration: WebhookRegistration): string | null {
  // Managed subscriptions pull from a broker and must never advertise a local ingress URL.
  if (registration.delivery_mode !== "direct" || !registration.callback_url) return null;
  try {
    const url = new URL(registration.callback_url);
    // Persisted URLs still cross a display boundary; reject credentials and non-HTTP schemes.
    if (!["https:", "http:"].includes(url.protocol) || url.username || url.password) return null;
    return registration.callback_url;
  } catch { return null; }
}

/** Search includes the visible service tag and registration identities without inspecting secrets. */
export function matchesWebhook(registration: WebhookListing, search: string): boolean {
  const value = search.trim().toLowerCase();
  // Older callers can omit the canonical reference without breaking display-name search.
  return [registration.label, registration.service_name, registration.service_ref || "", registration.callback_url, registration.slug].some((field) => field.toLowerCase().includes(value));
}

/** Exact receiving-route links remain distinct from the public provider callback URL. */
export function webhookDetailPath(registration: Pick<WebhookListing, "service_id" | "slug">): string {
  return `/integrations/webhooks/${encodeURIComponent(registration.service_id)}/${encodeURIComponent(registration.slug)}`;
}
