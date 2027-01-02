import type { SecretMeta, SpecImportDiscoveryAuth } from "~/lib/api";

const NIL_UUID = "00000000-0000-0000-0000-000000000000";
const BUCKET_SECRET_PREFIX = "secret:";

export type DiscoveryCredentialGroup = "current_service" | "bucket_secret" | "other_service";

export interface DiscoveryCredentialOption {
  optionKey: string;
  label: string;
  group: DiscoveryCredentialGroup;
  secret: string;
  serviceID?: string;
  defaultHeaderHint: string;
}

/** Reports whether a secret's optional ISO expiration timestamp is already in the past. */
function isExpiredSecret(expiresAt: string | undefined, nowMs: number): boolean {
  // Omitted expiration timestamps represent non-expiring credentials.
  if (!expiresAt) return false;
  const parsed = Date.parse(expiresAt);
  // Ignore unparseable timestamps on the client so server-side validation stays authoritative.
  if (Number.isNaN(parsed)) return false;
  return parsed <= nowMs;
}

/** Normalizes a service_id string, treating empty or all-zero UUIDs as absent (generic bucket secret). */
function normalizeServiceID(serviceID?: string | null): string {
  const trimmed = (serviceID ?? "").trim();
  // Engine represents service-independent bucket secrets with either an empty string or the nil UUID.
  if (!trimmed || trimmed === NIL_UUID) return "";
  return trimmed;
}

/** Strips the internal "secret:" storage prefix from generic bucket secret key names for display and wire selectors. */
export function stripBucketSecretPrefix(keyName: string): string {
  const trimmed = keyName.trim();
  // Preserve unprefixed names as-is while removing the canonical "secret:" namespace prefix.
  if (trimmed.startsWith(BUCKET_SECRET_PREFIX)) {
    return trimmed.slice(BUCKET_SECRET_PREFIX.length);
  }
  return trimmed;
}

/** Filters and orders single-token bucket secrets eligible for HTTP header discovery (current service first, then bucket secrets). */
export function listEligibleDiscoveryCredentials(
  secrets: SecretMeta[] | undefined,
  currentServiceID?: string,
  nowMs: number = Date.now(),
): DiscoveryCredentialOption[] {
  // Return an empty list cleanly when secret metadata has not loaded or is unavailable.
  if (!secrets || secrets.length === 0) return [];
  const targetServiceID = normalizeServiceID(currentServiceID);
  const currentService: DiscoveryCredentialOption[] = [];
  const bucketSecrets: DiscoveryCredentialOption[] = [];
  const otherServices: DiscoveryCredentialOption[] = [];

  for (const item of secrets) {
    // Exclude multi-field credential families (such as OAuth client pairs, mTLS cert+key, or Basic user+password).
    if (item.key_names && item.key_names.length > 1) continue;
    // Skip credentials that have already expired so users are not steered toward rejected secrets.
    if (isExpiredSecret(item.expires_at, nowMs)) continue;

    const credType = (item.credential_type ?? "").trim().toLowerCase();
    const svcID = normalizeServiceID(item.service_id);
    const rawKey = (item.key_name ?? "").trim();
    // Ignore malformed metadata rows missing a storage key name.
    if (!rawKey) continue;

    // Generic service-independent bucket secrets work across any MCP, A2A, OpenAPI, or GraphQL URL.
    if (credType === "bucket_secret" || !svcID) {
      const cleanName = stripBucketSecretPrefix(rawKey);
      // Skip empty names after prefix stripping.
      if (!cleanName) continue;
      bucketSecrets.push({
        optionKey: `bucket:${cleanName}`,
        label: `${cleanName} (Bucket secret)`,
        group: "bucket_secret",
        secret: cleanName,
        defaultHeaderHint: "Authorization (Bearer <secret>)",
      });
      continue;
    }

    // Admit single-value service Bearer and API-key credentials stored in the bucket.
    if (credType !== "bearer" && credType !== "api_key" && credType !== "apikey") {
      continue;
    }

    const serviceLabel = (item.service_name || item.service_slug || "Service").trim();
    const isApiKey = credType === "api_key" || credType === "apikey";
    const typeBadge = isApiKey ? "API key" : "Bearer";
    const defaultHeaderHint = isApiKey ? rawKey : "Authorization (Bearer <secret>)";
    const isCurrent = Boolean(targetServiceID && svcID === targetServiceID);
    const option: DiscoveryCredentialOption = {
      optionKey: `service:${svcID}:${rawKey}`,
      label: `${serviceLabel} · ${rawKey} (${typeBadge})`,
      group: isCurrent ? "current_service" : "other_service",
      secret: rawKey,
      serviceID: svcID,
      defaultHeaderHint,
    };

    // Prioritize the current service's own credentials at the top of the picker.
    if (isCurrent) {
      currentService.push(option);
    } else {
      otherServices.push(option);
    }
  }

  return [...currentService, ...bucketSecrets, ...otherServices];
}

/** Detects discovery errors caused by missing or rejected upstream authentication so the UI can auto-expand credential selection. */
export function isDiscoveryAuthError(errorMessage?: string): boolean {
  const normalized = (errorMessage ?? "").toLowerCase();
  // Blank error strings never trigger authentication auto-expansion.
  if (!normalized) return false;
  return (
    normalized.includes("requires authentication to discover") ||
    normalized.includes("select a discovery credential") ||
    normalized.includes("discovery authentication failed") ||
    normalized.includes("http 401") ||
    normalized.includes("http 403")
  );
}

export interface SearchableOptionItem {
  value: string;
  label: string;
  badge?: string;
  searchText?: string;
}

export interface SearchableOptionGroup {
  label?: string;
  items: SearchableOptionItem[];
}

/** Formats a bucket display label without duplicating "(default)" when the bucket is already named "default". */
export function formatBucketOptionLabel(bucket: { name: string; is_default?: boolean }): string {
  const name = bucket.name.trim();
  // Avoid redundant "default (default)" wording while still highlighting custom-named default buckets.
  if (bucket.is_default && name.toLowerCase() !== "default") {
    return `${name} (default)`;
  }
  return name;
}

/** Filters grouped searchable select options case-insensitively across labels, badges, and extra search text, dropping empty groups. */
export function filterSearchableGroups(
  groups: SearchableOptionGroup[],
  query: string,
): SearchableOptionGroup[] {
  const term = query.trim().toLocaleLowerCase();
  // Preserve every non-empty group in original priority order when the search input is blank.
  if (!term) {
    return groups.filter((group) => group.items.length > 0);
  }
  return groups
    .map((group) => ({
      ...group,
      items: group.items.filter((item) => {
        const haystack = `${item.label} ${item.badge ?? ""} ${item.searchText ?? ""} ${group.label ?? ""}`.toLocaleLowerCase();
        return haystack.includes(term);
      }),
    }))
    // Omit headings that have no matching options for the active search term.
    .filter((group) => group.items.length > 0);
}

/** Constructs the wire SpecImportDiscoveryAuth object when enabled and populated, returning undefined for anonymous discovery. */
export function buildDiscoveryAuthPayload(input: {
  enabled: boolean;
  bucketName?: string;
  secret?: string;
  serviceID?: string;
  header?: string;
}): SpecImportDiscoveryAuth | undefined {
  // Anonymous discovery omits discovery_auth completely so normal plans incur zero secret-lookup overhead.
  if (!input.enabled) return undefined;
  const secret = (input.secret ?? "").trim();
  // Do not emit an incomplete discovery_auth object before a credential is chosen or typed.
  if (!secret) return undefined;
  const bucket = (input.bucketName ?? "").trim();
  const serviceID = normalizeServiceID(input.serviceID);
  const header = (input.header ?? "").trim();
  return {
    ...(bucket ? { bucket } : {}),
    secret,
    ...(serviceID ? { service_id: serviceID } : {}),
    ...(header ? { header } : {}),
  };
}
