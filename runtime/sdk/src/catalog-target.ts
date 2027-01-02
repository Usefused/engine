const MAX_OPERATION_LENGTH = 512;
const MAX_BASE_TARGET_LENGTH = 128;
const MAX_ACTIVITY_LENGTH = 128;

const WHITESPACE_OR_CONTROL_PATTERN = /[\x00-\x20\x7f]/;
const PLAIN_BASE_TARGET_PATTERN = /^[a-z0-9][a-z0-9._-]{0,127}$/;
const SCOPED_BASE_TARGET_PATTERN = /^@[a-z0-9](?:[a-z0-9_-]{0,61}[a-z0-9])?\/[a-z0-9](?:[a-z0-9._-]{0,61}[a-z0-9])?$/;
const CATALOG_ACTIVITY_PATTERN = /^[A-Za-z0-9][A-Za-z0-9_.-]*(?:\/[A-Za-z0-9_][A-Za-z0-9_.-]*)*$/;

/** Report whether a secondary surface segment is one of Fused's closed-set surfaces (`"mcp"` or `"a2a"`). */
export function isValidOperationSurface(surface: string): boolean {
  return surface === 'mcp' || surface === 'a2a';
}

/** Report whether target carries an inline `@<version>` delimiter outside a leading `@<provider>/` prefix. */
function hasInlineVersionPin(target: string): boolean {
  // Provider-scoped targets reserve index 0 for `@<provider>/<slug>`; any later `@` is an inline version suffix.
  if (target.startsWith('@')) {
    return target.slice(1).includes('@');
  }
  return target.includes('@');
}

/** Validate a base service or app target (`<slug>` or `@<provider>/<slug>`) without `/mcp`, `/a2a`, or `@<ver>`. */
export function isValidBaseCatalogTarget(raw: string): boolean {
  const lower = raw.toLowerCase();
  // Enforce length bounds and reject traversal, double hyphens, or inline version suffixes fail-closed.
  if (
    lower.length === 0 ||
    lower.length > MAX_BASE_TARGET_LENGTH ||
    lower.includes('..') ||
    lower.includes('--') ||
    hasInlineVersionPin(lower)
  ) {
    return false;
  }
  // Scoped `@<provider>/<slug>` targets must match the exact two-segment provider pattern without surface suffixes.
  if (lower.startsWith('@')) {
    return SCOPED_BASE_TARGET_PATTERN.test(lower);
  }
  return PLAIN_BASE_TARGET_PATTERN.test(lower);
}

/** Validate a catalog operation target with optional closed-set `/mcp` or `/a2a` surface qualification. */
export function isValidOperationTarget(raw: string): boolean {
  const lower = raw.toLowerCase();
  // Reject empty strings, traversal sequences, consecutive hyphens, and inline version pins fail-closed.
  if (lower.length === 0 || lower.includes('..') || lower.includes('--') || hasInlineVersionPin(lower)) {
    return false;
  }
  // Provider-scoped targets reserve the first `/` for `@<provider>/<slug>` and admit at most one trailing surface segment.
  if (lower.startsWith('@')) {
    const firstSlash = lower.indexOf('/');
    // Require non-empty provider and slug segments around the first `/`.
    if (firstSlash <= 1 || firstSlash >= lower.length - 1) {
      return false;
    }
    const rest = lower.slice(firstSlash + 1);
    const secondSlash = rest.indexOf('/');
    // Without a second `/`, validate the primary `@<provider>/<slug>` target directly.
    if (secondSlash === -1) {
      return isValidBaseCatalogTarget(lower);
    }
    const slug = rest.slice(0, secondSlash);
    const surface = rest.slice(secondSlash + 1);
    // Secondary surfaces require a non-empty slug, a closed-set surface name, and a valid scoped base target.
    if (slug.length === 0 || !isValidOperationSurface(surface)) {
      return false;
    }
    return isValidBaseCatalogTarget(lower.slice(0, firstSlash + 1 + slug.length));
  }
  const slashIdx = lower.indexOf('/');
  // Plain unqualified targets validate directly against base target grammar.
  if (slashIdx === -1) {
    return isValidBaseCatalogTarget(lower);
  }
  const slug = lower.slice(0, slashIdx);
  const surface = lower.slice(slashIdx + 1);
  // Plain qualified targets admit only `<slug>/mcp` or `<slug>/a2a` (rejecting extra slashes or arbitrary names).
  return isValidOperationSurface(surface) && isValidBaseCatalogTarget(slug);
}

/** Validate a concrete flat-catalog activity key on the right of `:` without traversal or malformed slashes. */
export function isValidCatalogActivity(activity: string): boolean {
  // Enforce length bounds and reject dot-traversal or consecutive-slash sequences before regex matching.
  if (
    activity.length === 0 ||
    activity.length > MAX_ACTIVITY_LENGTH ||
    activity.includes('..') ||
    activity.includes('//')
  ) {
    return false;
  }
  return CATALOG_ACTIVITY_PATTERN.test(activity);
}

/** Validate a flat-catalog operation selector (`<target>[/mcp|/a2a]:<op|*>`) fail-closed. */
export function validateFlatOperation(
  value: unknown,
  label: string,
  options: { readonly allowWildcard: boolean },
): string {
  // Require a bounded non-whitespace string before splitting on `:`.
  if (
    typeof value !== 'string' ||
    value.length === 0 ||
    value.length > MAX_OPERATION_LENGTH ||
    WHITESPACE_OR_CONTROL_PATTERN.test(value)
  ) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const colonIdx = value.indexOf(':');
  // Require exactly one `:` separating target namespace and activity name.
  if (colonIdx <= 0 || colonIdx >= value.length - 1 || value.indexOf(':', colonIdx + 1) !== -1) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const target = value.slice(0, colonIdx);
  const activity = value.slice(colonIdx + 1);
  // Reject malformed targets, inline version pins, and unknown surface qualifiers fail-closed.
  if (!isValidOperationTarget(target)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Permit `*` wildcard activities only for grant/narrowing allowlists, never for concrete calls.
  if (activity === '*') {
    if (!options.allowWildcard) {
      throw new Error(`Invalid Fused ${label}`);
    }
    return value;
  }
  // Concrete activity names must conform to flat-catalog identifier grammar.
  if (!isValidCatalogActivity(activity)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a bounded list of flat-catalog operation grants (`<target>[/mcp|/a2a]:<op|*>`) fail-closed. */
export function validateAllowOperationList(raw: unknown, label: string, maxEntries: number): string[] {
  // Reject non-arrays or excessively large allowlists before serialization or dispatch.
  if (!Array.isArray(raw) || raw.length > maxEntries) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const validated: string[] = [];
  for (const entry of raw) {
    validated.push(validateFlatOperation(entry, label, { allowWildcard: true }));
  }
  return validated;
}

/** Validate a base service or app target key for `versionPins`, `serviceBuckets`, `webhookBuckets`, or bindings. */
export function validateBaseCatalogTarget(value: unknown, label: string): string {
  // Reject non-strings, whitespace/control characters, surface-qualified keys, and inline version pins fail-closed.
  if (
    typeof value !== 'string' ||
    value.length === 0 ||
    value.length > MAX_BASE_TARGET_LENGTH ||
    WHITESPACE_OR_CONTROL_PATTERN.test(value) ||
    !isValidBaseCatalogTarget(value)
  ) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}
