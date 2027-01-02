import { validateAllowOperationList, validateBaseCatalogTarget } from './catalog-target.js';
import type { FusedAllowOperation, FusedCatalog, RuntimeTransport } from './runtime-types.js';

/** Valid duration literal (for example `"10m"`, `"90s"`, `"1h"`) or whole-second number. */
export type GrantDuration = string | number;

/** Outbound connection binding policy for an Execution Grant. */
export type GrantBindingMode = 'dynamic' | 'fixed';

/** End-user `actor_token` enforcement policy for an Execution Grant. */
export type GrantActorMode = 'none' | 'optional' | 'required';

/** Strict JSON scalar value accepted by Fused's non-regex OIDC claim predicates. */
export type GrantClaimScalar = string | number | boolean;

/** Closed set of non-regex declarative OIDC claim operators enforced by Fused Engine. */
export type GrantClaimRuleOp = 'eq' | 'in' | 'contains' | 'prefix' | 'exists';

/** One non-regex declarative predicate over verified OIDC JWT claims. */
export interface GrantClaimRule {
  readonly claim?: string;
  readonly path?: readonly string[];
  readonly op: GrantClaimRuleOp;
  readonly value?: GrantClaimScalar;
  readonly values?: readonly GrantClaimScalar[];
}

/** Shared optional end-user actor verification and TTL override controls on a trust binding. */
export interface TrustActorOptions {
  /** Optional OIDC provider name or UUID used to verify end-user `actor_token` JWTs. */
  readonly actorProvider?: string;
  /** Optional expected audience for `actor_token` JWTs. */
  readonly actorAudience?: string;
  /** Verified `actor_token` claim used to derive `end_user_ref` (Engine defaults to `"sub"`). */
  readonly actorClaimKey?: string;
  /** Optional binding-specific maximum minted token lifetime (`60s..1h`, e.g. `"10m"` or `600`). */
  readonly maxTtl?: GrantDuration;
}

/** Ergonomic GitHub Actions OIDC workload trust preset options. */
export interface GitHubTrustOptions extends TrustActorOptions {
  readonly name: string;
  readonly provider?: string;
  /** Immutable numeric GitHub org/user ID (`repository_owner_id`). */
  readonly ownerId?: string;
  /** Immutable numeric GitHub repository ID (`repository_id`). */
  readonly repoId?: string;
  /** Repository slug (`owner/repo`) matched against `repository`. */
  readonly repo?: string;
  /** Optional GitHub deployment environment matched against `environment`. */
  readonly env?: string;
  /** Optional git ref (for example `"refs/heads/main"`) matched against `ref`. */
  readonly ref?: string;
  /** Optional reusable workflow reference matched against `job_workflow_ref`. */
  readonly workflowRef?: string;
}

/** Ergonomic Kubernetes projected ServiceAccount OIDC workload trust preset options. */
export interface K8sTrustOptions extends TrustActorOptions {
  readonly name: string;
  readonly provider: string;
  /** Exact Kubernetes namespace pinned via `["kubernetes.io", "namespace"]`. */
  readonly namespace: string;
  /** Exact Kubernetes ServiceAccount name pinned via `["kubernetes.io", "serviceaccount", "name"]`. */
  readonly serviceAccount: string;
}

/** Ergonomic GCP Workload Identity OIDC trust preset options. */
export interface GcpTrustOptions extends TrustActorOptions {
  readonly name: string;
  readonly provider?: string;
  /** Immutable Google Service Account unique subject ID (`sub`). */
  readonly sub?: string;
  /** Verified Google Service Account email (`email` + auto-added `email_verified === true`). */
  readonly email?: string;
}

/** Generic OIDC workload trust binding options supporting convenience `claims` and raw `claimRules`. */
export interface OidcTrustOptions extends TrustActorOptions {
  readonly name: string;
  readonly provider: string;
  /** Convenience exact top-level claim pins converted to `eq` rules. */
  readonly claims?: Readonly<Record<string, GrantClaimScalar>>;
  /** Explicit non-regex claim rules evaluated in addition to `claims`. */
  readonly claimRules?: readonly GrantClaimRule[];
  /** Optional non-regex claim predicates enforced against verified `actor_token` JWTs. */
  readonly actorClaimRules?: readonly GrantClaimRule[];
}

/** Validated, frozen OIDC trust binding ready for serialization or `grant()` composition. */
export interface GrantTrustBinding {
  readonly kind: 'grant_trust_binding';
  readonly name: string;
  readonly provider: string;
  readonly claimRules: readonly GrantClaimRule[];
  readonly actorProvider?: string;
  readonly actorAudience?: string;
  readonly actorClaimKey?: string;
  readonly actorClaimRules?: readonly GrantClaimRule[];
  readonly maxTtlSec?: number;
}

/** Declarative Fused Execution Grant authoring configuration passed to `grant(name, config)`. */
export interface GrantDefinitionConfig<TCatalog = FusedCatalog> {
  readonly ownerTeam?: string;
  readonly bucket?: string;
  readonly serviceBuckets?: Readonly<Record<string, string>>;
  readonly webhookBuckets?: Readonly<Record<string, string>>;
  readonly allow?: readonly FusedAllowOperation<TCatalog>[];
  readonly events?: readonly string[];
  readonly transports?: readonly RuntimeTransport[];
  readonly versionPins?: Readonly<Record<string, string>>;
  readonly bindingMode?: GrantBindingMode;
  readonly actorMode?: GrantActorMode;
  readonly defaultTtl?: GrantDuration;
  readonly maxTtl?: GrantDuration;
  readonly capTtlToSubjectExp?: boolean;
  readonly allowStaticTokens?: boolean;
  readonly allowDeveloperMint?: boolean;
  readonly canDelegate?: boolean;
  readonly maxChildTtl?: GrantDuration;
  readonly rateLimitRpm?: number;
  readonly concurrencyLimit?: number;
  readonly trust?: readonly GrantTrustBinding[];
}

/** Validated, deeply frozen Execution Grant definition produced by `grant(name, config)`. */
export interface GrantDefinition {
  readonly kind: 'execution_grant';
  readonly name: string;
  readonly ownerTeam?: string;
  readonly bucket?: string;
  readonly serviceBuckets?: Readonly<Record<string, string>>;
  readonly webhookBuckets?: Readonly<Record<string, string>>;
  readonly allow?: readonly string[];
  readonly events?: readonly string[];
  readonly transports?: readonly RuntimeTransport[];
  readonly versionPins?: Readonly<Record<string, string>>;
  readonly bindingMode?: GrantBindingMode;
  readonly actorMode?: GrantActorMode;
  readonly defaultTtlSec?: number;
  readonly maxTtlSec?: number;
  readonly capTtlToSubjectExp?: boolean;
  readonly allowStaticTokens?: boolean;
  readonly allowDeveloperMint?: boolean;
  readonly canDelegate?: boolean;
  readonly maxChildTtlSec?: number;
  readonly rateLimitRpm?: number;
  readonly concurrencyLimit?: number;
  readonly trust?: readonly GrantTrustBinding[];
}

const MAX_GRANT_NAME_LENGTH = 256;
const MAX_IDENTIFIER_LENGTH = 256;
const MAX_AUDIENCE_LENGTH = 512;
const MAX_OPERATION_LENGTH = 512;
const MAX_ALLOW_ENTRIES = 1000;
const MAX_MAP_ENTRIES = 256;
const MAX_TRUST_BINDINGS = 64;
const MAX_CLAIM_RULES = 32;
const MAX_CLAIM_PATH_DEPTH = 8;
const MAX_IN_RULE_VALUES = 64;
const MIN_GRANT_TTL_SEC = 60;
const MAX_GRANT_TTL_SEC = 3600;
const MAX_INT32 = 2_147_483_647;

const OWNER_TEAM_PATTERN = /^[a-z0-9][a-z0-9._-]{0,127}$/;
const CONTROL_CHAR_PATTERN = /[\x00-\x1f\x7f]/;
const WHITESPACE_OR_CONTROL_PATTERN = /[\x00-\x20\x7f]/;
const UNSAFE_PATH_CHARS_PATTERN = /[\\/?#]/;
const PLAIN_SECONDS_PATTERN = /^(\d+)$/;
const DURATION_UNITS_PATTERN = /^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$/;

const ALLOWED_TRANSPORTS: ReadonlySet<string> = new Set<RuntimeTransport>(['runtime', 'mcp', 'webhooks']);
const ALLOWED_BINDING_MODES: ReadonlySet<string> = new Set<GrantBindingMode>(['dynamic', 'fixed']);
const ALLOWED_ACTOR_MODES: ReadonlySet<string> = new Set<GrantActorMode>(['none', 'optional', 'required']);
const ALLOWED_CLAIM_OPS: ReadonlySet<string> = new Set<GrantClaimRuleOp>(['eq', 'in', 'contains', 'prefix', 'exists']);
const ALLOWED_PREFIX_DELIMITERS = new Set(['/', ':', '-', '.']);

const STRONG_IDENTITY_CLAIMS: ReadonlySet<string> = new Set([
  'sub',
  'azp',
  'appid',
  'client_id',
  'cid',
  'oid',
  'email',
  'repository_id',
  'repository_owner_id',
  'repository',
  'job_workflow_ref',
  'kubernetes.io/serviceaccount/service-account.name',
]);

const ALLOWED_GRANT_CONFIG_KEYS: ReadonlySet<string> = new Set([
  'ownerTeam',
  'bucket',
  'serviceBuckets',
  'webhookBuckets',
  'allow',
  'events',
  'transports',
  'versionPins',
  'bindingMode',
  'actorMode',
  'defaultTtl',
  'maxTtl',
  'capTtlToSubjectExp',
  'allowStaticTokens',
  'allowDeveloperMint',
  'canDelegate',
  'maxChildTtl',
  'rateLimitRpm',
  'concurrencyLimit',
  'trust',
]);

const ALLOWED_CLAIM_RULE_KEYS: ReadonlySet<string> = new Set(['claim', 'path', 'op', 'value', 'values']);
const ALLOWED_TRUST_BINDING_KEYS: ReadonlySet<string> = new Set([
  'kind',
  'name',
  'provider',
  'claimRules',
  'actorProvider',
  'actorAudience',
  'actorClaimKey',
  'actorClaimRules',
  'maxTtlSec',
]);
const ALLOWED_GITHUB_TRUST_KEYS: ReadonlySet<string> = new Set([
  'name',
  'provider',
  'ownerId',
  'repoId',
  'repo',
  'env',
  'ref',
  'workflowRef',
  'actorProvider',
  'actorAudience',
  'actorClaimKey',
  'maxTtl',
]);
const ALLOWED_K8S_TRUST_KEYS: ReadonlySet<string> = new Set([
  'name',
  'provider',
  'namespace',
  'serviceAccount',
  'actorProvider',
  'actorAudience',
  'actorClaimKey',
  'maxTtl',
]);
const ALLOWED_GCP_TRUST_KEYS: ReadonlySet<string> = new Set([
  'name',
  'provider',
  'sub',
  'email',
  'actorProvider',
  'actorAudience',
  'actorClaimKey',
  'maxTtl',
]);
const ALLOWED_OIDC_TRUST_KEYS: ReadonlySet<string> = new Set([
  'name',
  'provider',
  'claims',
  'claimRules',
  'actorProvider',
  'actorAudience',
  'actorClaimKey',
  'actorClaimRules',
  'maxTtl',
]);

/** Verify that a candidate is a plain object (excluding null, primitives, arrays, and class instances). */
function isPlainObject(value: unknown): value is Record<string, unknown> {
  // Reject non-objects, null, and arrays before inspecting prototype chains.
  if (value === null || typeof value !== 'object' || Array.isArray(value)) {
    return false;
  }
  const proto = Object.getPrototypeOf(value);
  return proto === null || proto === Object.prototype;
}

/** Reject unknown or symbol keys on configuration objects so typos fail closed immediately. */
function assertAllowedObjectKeys(record: Record<string, unknown>, allowed: ReadonlySet<string>, label: string): void {
  // Symbol keys cannot survive JSON serialization and must never smuggle config metadata.
  if (Object.getOwnPropertySymbols(record).length > 0) {
    throw new Error(`${label} cannot contain symbol keys`);
  }
  for (const key of Object.keys(record)) {
    // Unknown keys indicate a typo or unsupported field and must fail closed.
    if (!allowed.has(key)) {
      throw new Error(`${label} does not allow option "${key}"`);
    }
  }
}

/** Validate a non-empty bounded string rejecting control characters and optional whitespace. */
function validateBoundedText(
  value: unknown,
  maxLength: number,
  label: string,
  forbidWhitespace: boolean,
): string {
  // Require a non-empty string within the declared ceiling.
  if (typeof value !== 'string' || value.length === 0 || value.length > maxLength) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const forbidden = forbidWhitespace ? WHITESPACE_OR_CONTROL_PATTERN : CONTROL_CHAR_PATTERN;
  // Block ASCII control characters (and whitespace for strict identifiers).
  if (forbidden.test(value)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Reject leading/trailing padding on human-readable names so values stay canonical.
  if (value.trim() !== value) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate a Grant identifier safe for URL paths, JSON payloads, and CLI positional args. */
function validateGrantIdentifier(name: unknown): string {
  const valid = validateBoundedText(name, MAX_GRANT_NAME_LENGTH, 'grant name', true);
  // Reject leading hyphens, path separators, query/fragment chars, and traversal segments.
  if (valid.startsWith('-') || UNSAFE_PATH_CHARS_PATTERN.test(valid) || valid === '.' || valid.includes('..')) {
    throw new Error(`Invalid Fused grant name: ${valid}`);
  }
  return valid;
}

/** Validate an optional owning team slug or UUID matching Engine naming conventions. */
function validateOptionalOwnerTeam(value: unknown): string | undefined {
  // Omitting ownerTeam leaves the Grant owned at workspace/creator scope.
  if (value === undefined) {
    return undefined;
  }
  // Require a lowercase trimmed slug or UUID without path traversal segments.
  if (typeof value !== 'string' || !OWNER_TEAM_PATTERN.test(value) || value.includes('..')) {
    throw new Error('Invalid Fused grant ownerTeam');
  }
  return value;
}

/** Validate a positive 32-bit integer ceiling such as rateLimitRpm or concurrencyLimit. */
function validateOptionalPositiveInt32(value: unknown, label: string): number | undefined {
  // Omitting a quota leaves Engine defaults intact.
  if (value === undefined) {
    return undefined;
  }
  // Reject non-integers, booleans, zero, negative, or overflowing values fail-closed.
  if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 1 || value > MAX_INT32) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Validate an optional boolean policy toggle without silently coercing truthy/falsy values. */
function validateOptionalBoolean(value: unknown, label: string): boolean | undefined {
  // Absent booleans defer cleanly to Engine's fail-closed defaults.
  if (value === undefined) {
    return undefined;
  }
  // Require strict boolean literals so strings like "false" never misconfigure policy.
  if (typeof value !== 'boolean') {
    throw new Error(`Invalid Fused ${label}`);
  }
  return value;
}

/** Parse a whole-second number or Go-style duration string (`"10m"`, `"1h"`, `"90s"`, `"600"`) within bounds. */
function parseDurationSeconds(value: unknown, label: string, minSec: number, maxSec: number): number {
  let seconds: number;
  // Accept explicit whole-second safe integers directly.
  if (typeof value === 'number') {
    // Reject fractional, NaN, Infinity, or unsafe integer durations.
    if (!Number.isSafeInteger(value)) {
      throw new Error(`Invalid Fused ${label}`);
    }
    seconds = value;
  } else if (typeof value === 'string') {
    seconds = parseDurationString(value, label);
  } else {
    throw new Error(`Invalid Fused ${label}`);
  }
  // Enforce Engine's SQL/API lifetime range before authoring completes.
  if (seconds < minSec || seconds > maxSec) {
    throw new Error(`Fused ${label} must be between ${minSec} and ${maxSec} seconds`);
  }
  return seconds;
}

/** Parse a trimmed duration string (`"600"`, `"10m"`, `"1h30m"`, `"90s"`) into whole seconds. */
function parseDurationString(raw: string, label: string): number {
  // Reject empty, padded, or control-bearing duration strings upfront.
  if (raw.length === 0 || raw.trim() !== raw || CONTROL_CHAR_PATTERN.test(raw)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const plainMatch = PLAIN_SECONDS_PATTERN.exec(raw);
  // Plain unsigned integer strings represent whole seconds directly.
  if (plainMatch) {
    const parsed = Number(plainMatch[1]);
    // Guard against precision loss on excessively large digit sequences.
    if (!Number.isSafeInteger(parsed)) {
      throw new Error(`Invalid Fused ${label}`);
    }
    return parsed;
  }
  const unitMatch = DURATION_UNITS_PATTERN.exec(raw);
  // Require at least one valid h/m/s unit component (rejecting empty, negative, fractional, or ms values).
  if (!unitMatch || (!unitMatch[1] && !unitMatch[2] && !unitMatch[3])) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const hours = unitMatch[1] ? Number(unitMatch[1]) : 0;
  const minutes = unitMatch[2] ? Number(unitMatch[2]) : 0;
  const secs = unitMatch[3] ? Number(unitMatch[3]) : 0;
  const total = hours * 3600 + minutes * 60 + secs;
  // Guard against numeric overflow on huge unit multipliers.
  if (!Number.isSafeInteger(total)) {
    throw new Error(`Invalid Fused ${label}`);
  }
  return total;
}

/** Validate a bounded list of non-empty scope strings (`events`). */
function validateScopeList(raw: unknown, label: string): readonly string[] | undefined {
  // Absent scope lists are validated together with the companion list by the caller.
  if (raw === undefined) {
    return undefined;
  }
  // Reject non-arrays or excessively large scope lists fail-closed.
  if (!Array.isArray(raw) || raw.length > MAX_ALLOW_ENTRIES) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const out: string[] = [];
  for (const item of raw) {
    out.push(validateBoundedText(item, MAX_OPERATION_LENGTH, label, true));
  }
  return Object.freeze(out);
}

/** Validate an optional base-target-keyed string map (`serviceBuckets`, `webhookBuckets`, `versionPins`). */
function validateStringMap(raw: unknown, label: string): Readonly<Record<string, string>> | undefined {
  // Omit absent optional maps so serialized definitions stay compact.
  if (raw === undefined) {
    return undefined;
  }
  // Reject non-objects and symbol keys before copying entries.
  if (!isPlainObject(raw) || Object.getOwnPropertySymbols(raw).length > 0) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const entries = Object.entries(raw);
  // Keep map cardinality bounded locally.
  if (entries.length > MAX_MAP_ENTRIES) {
    throw new Error(`Invalid Fused ${label}`);
  }
  const out: Record<string, string> = {};
  for (const [key, value] of entries) {
    // Pin and bucket maps stay keyed strictly on base targets without `/mcp` or `/a2a` surface suffixes.
    const validKey = validateBaseCatalogTarget(key, `${label} target`);
    const validVal = validateBoundedText(value, MAX_OPERATION_LENGTH, `${label} value`, true);
    out[validKey] = validVal;
  }
  return Object.freeze(out);
}

/** Validate an optional runtime transports list against Fused's closed set. */
function validateGrantTransports(raw: unknown): readonly RuntimeTransport[] | undefined {
  // Omitting transports lets Engine apply its default `["runtime", "mcp"]`.
  if (raw === undefined) {
    return undefined;
  }
  // Explicit empty transport arrays authorize nothing and must fail closed.
  if (!Array.isArray(raw) || raw.length === 0) {
    throw new Error('Invalid Fused grant transports');
  }
  const seen = new Set<RuntimeTransport>();
  const out: RuntimeTransport[] = [];
  for (const item of raw) {
    // Reject unrecognized transport literals before leaving the SDK.
    if (typeof item !== 'string' || !ALLOWED_TRANSPORTS.has(item)) {
      throw new Error(`Invalid Fused grant transport: ${String(item)}`);
    }
    const transport = item as RuntimeTransport;
    // Deduplicate while preserving caller order.
    if (!seen.has(transport)) {
      seen.add(transport);
      out.push(transport);
    }
  }
  return Object.freeze(out);
}

/** Validate an optional enum option against a closed allowed set. */
function validateClosedEnum<T extends string>(raw: unknown, allowed: ReadonlySet<string>, label: string): T | undefined {
  // Omitted enum fields defer to Engine's defaults.
  if (raw === undefined) {
    return undefined;
  }
  // Reject values outside the closed set fail-closed.
  if (typeof raw !== 'string' || !allowed.has(raw)) {
    throw new Error(`Invalid Fused ${label}: ${String(raw)}`);
  }
  return raw as T;
}

/** Validate that a value is a strict JSON scalar (string, boolean, or exact safe integer). */
function validateClaimScalar(value: unknown, label: string): GrantClaimScalar {
  // Strings and booleans preserve exact JSON scalar types without coercion.
  if (typeof value === 'string' || typeof value === 'boolean') {
    return value;
  }
  // Numbers must be exact safe integers matching Engine's non-coercive int64 rule checks.
  if (typeof value === 'number' && Number.isSafeInteger(value)) {
    return value;
  }
  throw new Error(`Invalid Fused ${label}: expected string, boolean, or safe integer`);
}

/** Validate a `prefix` claim rule value requires a trailing hierarchical delimiter (`/`, `:`, `-`, or `.`). */
function validatePrefixValue(value: unknown): string {
  // Prefix operands must be non-empty strings of at least 2 characters without control chars.
  if (typeof value !== 'string' || value.length < 2 || CONTROL_CHAR_PATTERN.test(value)) {
    throw new Error('Invalid Fused claim rule prefix value');
  }
  const lastChar = value[value.length - 1]!;
  // Require an explicit trailing boundary delimiter so "org/app" cannot match "org/app-evil".
  if (!ALLOWED_PREFIX_DELIMITERS.has(lastChar)) {
    throw new Error('Fused prefix claim rule must end with "/", ":", "-", or "."');
  }
  // Reject trivial delimiter-only prefixes such as "/" or "::".
  if (value.replace(/[/:\-.]+$/g, '').length === 0) {
    throw new Error('Fused prefix claim rule cannot consist solely of delimiters');
  }
  return value;
}

/** Validate the mutually exclusive target (`claim` vs `path`) of a single `GrantClaimRule`. */
function validateClaimRuleTarget(
  raw: Record<string, unknown>,
): { readonly claim?: string; readonly path?: readonly string[] } {
  const hasClaim = raw.claim !== undefined;
  const hasPath = raw.path !== undefined;
  // Exactly one of `claim` or `path` must be set so lookup semantics stay unambiguous.
  if (hasClaim === hasPath) {
    throw new Error('Fused claim rule must set exactly one of "claim" or "path"');
  }
  // Validate literal top-level claim key when `claim` is specified.
  if (hasClaim) {
    const claim = validateBoundedText(raw.claim, MAX_IDENTIFIER_LENGTH, 'claim name', false);
    return { claim };
  }
  // Validate nested JSON path segments within Engine's max depth (1..8).
  if (!Array.isArray(raw.path) || raw.path.length === 0 || raw.path.length > MAX_CLAIM_PATH_DEPTH) {
    throw new Error(`Fused claim rule path must contain between 1 and ${MAX_CLAIM_PATH_DEPTH} segments`);
  }
  const segments = raw.path.map(seg => validateBoundedText(seg, MAX_IDENTIFIER_LENGTH, 'claim path segment', false));
  return { path: Object.freeze(segments) };
}

/** Validate and freeze a single non-regex `GrantClaimRule` matching Engine's `ValidateClaimRule`. */
function validateClaimRule(raw: unknown): GrantClaimRule {
  // Reject non-objects and unknown keys before reading operator operands.
  if (!isPlainObject(raw)) {
    throw new Error('Invalid Fused claim rule');
  }
  assertAllowedObjectKeys(raw, ALLOWED_CLAIM_RULE_KEYS, 'Fused claim rule');
  const target = validateClaimRuleTarget(raw);
  const op = raw.op;
  // Restrict operators strictly to Engine's closed non-regex set.
  if (typeof op !== 'string' || !ALLOWED_CLAIM_OPS.has(op)) {
    throw new Error(`Unsupported Fused claim rule operator: ${String(op)}`);
  }
  // Enforce operator-specific operand constraints fail-closed.
  if (op === 'eq' || op === 'contains') {
    // `eq` and `contains` accept exactly one scalar `value` and forbid `values`.
    if (raw.values !== undefined) {
      throw new Error(`Fused "${op}" claim rule must not set "values"`);
    }
    const value = validateClaimScalar(raw.value, `${op} claim value`);
    return Object.freeze({ ...target, op, value });
  }
  if (op === 'in') {
    // `in` accepts 1..64 scalar literals in `values` and forbids `value`.
    if (raw.value !== undefined) {
      throw new Error('Fused "in" claim rule must not set "value"');
    }
    if (!Array.isArray(raw.values) || raw.values.length === 0 || raw.values.length > MAX_IN_RULE_VALUES) {
      throw new Error(`Fused "in" claim rule requires between 1 and ${MAX_IN_RULE_VALUES} values`);
    }
    const values = Object.freeze(raw.values.map(item => validateClaimScalar(item, 'in claim value')));
    return Object.freeze({ ...target, op, values });
  }
  if (op === 'prefix') {
    // `prefix` accepts one delimiter-terminated string in `value` and forbids `values`.
    if (raw.values !== undefined) {
      throw new Error('Fused "prefix" claim rule must not set "values"');
    }
    const value = validatePrefixValue(raw.value);
    return Object.freeze({ ...target, op, value });
  }
  // `exists` accepts no operand values.
  if (raw.value !== undefined || raw.values !== undefined) {
    throw new Error('Fused "exists" claim rule must not set "value" or "values"');
  }
  return Object.freeze({ ...target, op: 'exists' });
}

/** Check whether a claim rule targets a nested path matching the expected segments byte-for-byte. */
function pathEquals(path: readonly string[] | undefined, expected: readonly string[]): boolean {
  // Reject missing or different-length paths immediately.
  if (!path || path.length !== expected.length) {
    return false;
  }
  return expected.every((segment, index) => path[index] === segment);
}

/** Check whether a rule uses a constraining operator (`eq`, `in`, or `prefix`, never mere `exists`). */
function isConstrainingOp(op: GrantClaimRuleOp): boolean {
  return op === 'eq' || op === 'in' || op === 'prefix';
}

/** Verify Engine's universal anti-confused-deputy baseline: at least one strong identity claim is pinned. */
function hasStrongIdentityConstraint(rules: readonly GrantClaimRule[]): boolean {
  for (const rule of rules) {
    // Existence and array-membership checks alone do not pin a specific principal identity.
    if (!isConstrainingOp(rule.op)) {
      continue;
    }
    // Match Engine's recognized top-level strong identity claims.
    if (rule.claim !== undefined && STRONG_IDENTITY_CLAIMS.has(rule.claim)) {
      return true;
    }
    // Match Kubernetes projected ServiceAccount nested name path.
    if (pathEquals(rule.path, ['kubernetes.io', 'serviceaccount', 'name'])) {
      return true;
    }
  }
  return false;
}

/** Check whether a claim rule references Kubernetes ServiceAccount claims or `system:` subjects. */
function isKubernetesRule(rule: GrantClaimRule): boolean {
  // Detect nested `kubernetes.io` path claims.
  if (rule.path && rule.path[0] === 'kubernetes.io') {
    return true;
  }
  // Detect legacy slash-delimited `kubernetes.io/` claims.
  if (rule.claim && rule.claim.startsWith('kubernetes.io/')) {
    return true;
  }
  // Detect Kubernetes `system:` subject patterns on `sub` rules.
  if (rule.claim === 'sub') {
    if (typeof rule.value === 'string' && rule.value.startsWith('system:')) {
      return true;
    }
    if (rule.values?.some(v => typeof v === 'string' && v.startsWith('system:'))) {
      return true;
    }
  }
  return false;
}

/** Check whether any string operand in a claim rule contains a wildcard `*`. */
function ruleContainsWildcard(rule: GrantClaimRule): boolean {
  // Reject wildcard characters in single-value rules.
  if (typeof rule.value === 'string' && rule.value.includes('*')) {
    return true;
  }
  // Reject wildcard characters in set-valued rules.
  return rule.values?.some(v => typeof v === 'string' && v.includes('*')) === true;
}

/** Check whether a string is strictly `system:serviceaccount:<ns>:<sa>` without wildcards. */
function isExactK8sServiceAccountSub(value: string): boolean {
  const parts = value.split(':');
  // Require exact 4-segment ServiceAccount subject format with non-empty wildcard-free namespace and SA.
  return (
    parts.length === 4 &&
    parts[0] === 'system' &&
    parts[1] === 'serviceaccount' &&
    parts[2]!.length > 0 &&
    parts[3]!.length > 0 &&
    !parts[2]!.includes('*') &&
    !parts[3]!.includes('*')
  );
}

/** Check whether a rule uses `eq` or `in` with non-empty, wildcard-free strings. */
function isExactK8sStringPin(rule: GrantClaimRule): boolean {
  // Only exact `eq` or `in` rules can pin Kubernetes namespace or ServiceAccount names.
  if (rule.op === 'eq') {
    return typeof rule.value === 'string' && rule.value.trim().length > 0 && !rule.value.includes('*');
  }
  if (rule.op === 'in') {
    return (
      rule.values !== undefined &&
      rule.values.length > 0 &&
      rule.values.every(v => typeof v === 'string' && v.trim().length > 0 && !v.includes('*'))
    );
  }
  return false;
}

/** Inspect a Kubernetes `sub` rule for namespace and serviceaccount pinning without wildcards. */
function inspectK8sSubPin(rule: GrantClaimRule): { readonly ns: boolean; readonly sa: boolean } {
  // Exact `eq`/`in` subject values pin both namespace and SA when every value matches `system:serviceaccount:<ns>:<sa>`.
  if (rule.op === 'eq' && typeof rule.value === 'string' && isExactK8sServiceAccountSub(rule.value)) {
    return { ns: true, sa: true };
  }
  if (
    rule.op === 'in' &&
    rule.values !== undefined &&
    rule.values.length > 0 &&
    rule.values.every(v => typeof v === 'string' && isExactK8sServiceAccountSub(v))
  ) {
    return { ns: true, sa: true };
  }
  // A `system:serviceaccount:<ns>:` prefix pins only the namespace, never the ServiceAccount.
  if (rule.op === 'prefix' && typeof rule.value === 'string' && rule.value.startsWith('system:serviceaccount:') && rule.value.endsWith(':')) {
    const ns = rule.value.slice('system:serviceaccount:'.length, -1);
    return { ns: ns.length > 0 && !ns.includes(':') && !ns.includes('*'), sa: false };
  }
  return { ns: false, sa: false };
}

/** Enforce Kubernetes anti-confused-deputy guardrails (both namespace and serviceaccount pinned, zero wildcards). */
function enforceKubernetesGuardrails(rules: readonly GrantClaimRule[]): void {
  // Only apply Kubernetes-specific guardrails when at least one rule references K8s claims/subjects.
  if (!rules.some(isKubernetesRule)) {
    return;
  }
  let hasNamespace = false;
  let hasServiceAccount = false;
  for (const rule of rules) {
    const isNsRule =
      pathEquals(rule.path, ['kubernetes.io', 'namespace']) ||
      rule.claim === 'kubernetes.io/serviceaccount/namespace';
    const isSaRule =
      pathEquals(rule.path, ['kubernetes.io', 'serviceaccount', 'name']) ||
      rule.claim === 'kubernetes.io/serviceaccount/service-account.name';
    // Unconditionally forbid wildcards in Kubernetes identity rules.
    if ((rule.claim === 'sub' || isNsRule || isSaRule) && ruleContainsWildcard(rule)) {
      throw new Error('Kubernetes trust bindings must not contain wildcards');
    }
    // Check `sub` rules for exact `system:serviceaccount:<ns>:<sa>` or namespace prefix pins.
    if (rule.claim === 'sub') {
      const pinned = inspectK8sSubPin(rule);
      hasNamespace = hasNamespace || pinned.ns;
      hasServiceAccount = hasServiceAccount || pinned.sa;
    }
    // Check explicit Kubernetes namespace pin rules.
    if (isNsRule && isExactK8sStringPin(rule)) {
      hasNamespace = true;
    }
    // Check explicit Kubernetes serviceaccount name pin rules.
    if (isSaRule && isExactK8sStringPin(rule)) {
      hasServiceAccount = true;
    }
  }
  // Require both namespace and serviceaccount pinning to prevent cross-pod impersonation.
  if (!hasNamespace || !hasServiceAccount) {
    throw new Error('Kubernetes trust bindings must constrain BOTH namespace and serviceAccount without wildcards');
  }
}

/** Validate shared optional actor and TTL override fields on a `trust.*` builder input. */
function buildTrustActorFields(options: TrustActorOptions): {
  readonly actorProvider?: string;
  readonly actorAudience?: string;
  readonly actorClaimKey?: string;
  readonly maxTtlSec?: number;
} {
  const fields: Record<string, unknown> = {};
  // Validate optional actor OIDC provider reference when supplied.
  if (options.actorProvider !== undefined) {
    fields.actorProvider = validateBoundedText(options.actorProvider, MAX_IDENTIFIER_LENGTH, 'trust actorProvider', true);
  }
  // Validate optional actor OIDC audience when supplied.
  if (options.actorAudience !== undefined) {
    fields.actorAudience = validateBoundedText(options.actorAudience, MAX_AUDIENCE_LENGTH, 'trust actorAudience', true);
  }
  // Validate optional actor JWT claim key when supplied.
  if (options.actorClaimKey !== undefined) {
    fields.actorClaimKey = validateBoundedText(options.actorClaimKey, MAX_IDENTIFIER_LENGTH, 'trust actorClaimKey', true);
  }
  // Validate optional binding-scoped max TTL override within Engine's 60..3600s bounds.
  if (options.maxTtl !== undefined) {
    fields.maxTtlSec = parseDurationSeconds(options.maxTtl, 'trust maxTtl', MIN_GRANT_TTL_SEC, MAX_GRANT_TTL_SEC);
  }
  return fields;
}

/** Construct a validated, frozen `GrantTrustBinding` from verified binding parts. */
function finalizeTrustBinding(
  name: string,
  provider: string,
  claimRules: readonly GrantClaimRule[],
  actorFields: ReturnType<typeof buildTrustActorFields>,
  actorClaimRules?: readonly GrantClaimRule[],
): GrantTrustBinding {
  // Enforce Engine's 1..32 claim rules ceiling on every trust binding.
  if (claimRules.length === 0 || claimRules.length > MAX_CLAIM_RULES) {
    throw new Error(`Fused trust binding must contain between 1 and ${MAX_CLAIM_RULES} claimRules`);
  }
  // Omit empty optional actorClaimRules so serialized bindings remain canonical.
  const actorRulesField =
    actorClaimRules !== undefined && actorClaimRules.length > 0
      ? { actorClaimRules: Object.freeze([...actorClaimRules]) }
      : {};
  return Object.freeze({
    kind: 'grant_trust_binding',
    name,
    provider,
    claimRules: Object.freeze([...claimRules]),
    ...actorFields,
    ...actorRulesField,
  });
}

/** Validate a GitHub Actions identifier option (rejecting whitespace, control chars, and wildcards). */
function validateGitHubStrictField(value: unknown, label: string): string {
  const valid = validateBoundedText(value, MAX_IDENTIFIER_LENGTH, label, true);
  // Reject wildcard patterns in GitHub identity pins to prevent accidental broad matching.
  if (valid.includes('*')) {
    throw new Error(`Invalid Fused ${label}: wildcards are not permitted`);
  }
  return valid;
}

/**
 * Build a GitHub Actions OIDC trust binding with anti-confused-deputy guardrails baked in.
 *
 * Defaults `provider` to `"github-actions"` and enforces immutable `ownerId` or `repoId`
 * pinning together with `repo`, `repoId`, or `workflowRef` scoping.
 */
function githubTrust(options: GitHubTrustOptions): GrantTrustBinding {
  // Reject missing or non-plain options bags upfront.
  if (!isPlainObject(options)) {
    throw new Error('trust.github() requires an options object');
  }
  assertAllowedObjectKeys(options, ALLOWED_GITHUB_TRUST_KEYS, 'trust.github()');
  const name = validateBoundedText(options.name, MAX_IDENTIFIER_LENGTH, 'trust binding name', false);
  const provider =
    options.provider !== undefined
      ? validateBoundedText(options.provider, MAX_IDENTIFIER_LENGTH, 'trust provider', true)
      : 'github-actions';

  const rules: GrantClaimRule[] = [];
  let hasImmutableId = false;
  let hasRepoOrWorkflow = false;

  // Pin immutable repository_owner_id when provided (defends against GitHub org rename takeover).
  if (options.ownerId !== undefined) {
    const ownerId = validateGitHubStrictField(options.ownerId, 'trust.github ownerId');
    rules.push(Object.freeze({ claim: 'repository_owner_id', op: 'eq', value: ownerId }));
    hasImmutableId = true;
  }
  // Pin immutable repository_id when provided (satisfies both immutable ID and repo scoping).
  if (options.repoId !== undefined) {
    const repoId = validateGitHubStrictField(options.repoId, 'trust.github repoId');
    rules.push(Object.freeze({ claim: 'repository_id', op: 'eq', value: repoId }));
    hasImmutableId = true;
    hasRepoOrWorkflow = true;
  }
  // Pin repository slug (`owner/repo`) when provided.
  if (options.repo !== undefined) {
    const repo = validateGitHubStrictField(options.repo, 'trust.github repo');
    rules.push(Object.freeze({ claim: 'repository', op: 'eq', value: repo }));
    hasRepoOrWorkflow = true;
  }
  // Pin optional GitHub deployment environment when provided.
  if (options.env !== undefined) {
    const env = validateBoundedText(options.env, MAX_IDENTIFIER_LENGTH, 'trust.github env', false);
    rules.push(Object.freeze({ claim: 'environment', op: 'eq', value: env }));
  }
  // Pin optional git ref (for example `refs/heads/main`) when provided.
  if (options.ref !== undefined) {
    const ref = validateBoundedText(options.ref, MAX_IDENTIFIER_LENGTH, 'trust.github ref', true);
    rules.push(Object.freeze({ claim: 'ref', op: 'eq', value: ref }));
  }
  // Pin optional reusable workflow reference (`job_workflow_ref`) when provided.
  if (options.workflowRef !== undefined) {
    const workflowRef = validateBoundedText(options.workflowRef, MAX_AUDIENCE_LENGTH, 'trust.github workflowRef', true);
    rules.push(Object.freeze({ claim: 'job_workflow_ref', op: 'eq', value: workflowRef }));
    hasRepoOrWorkflow = true;
  }

  // Enforce Engine's GitHub anti-confused-deputy invariant before returning.
  if (!hasImmutableId || !hasRepoOrWorkflow) {
    throw new Error(
      'trust.github() requires ownerId or repoId AND at least one of repo, repoId, or workflowRef',
    );
  }
  return finalizeTrustBinding(name, provider, rules, buildTrustActorFields(options));
}

/** Validate a Kubernetes namespace or ServiceAccount identifier without wildcards or colons. */
function validateK8sSegment(value: unknown, label: string): string {
  const valid = validateBoundedText(value, MAX_IDENTIFIER_LENGTH, label, true);
  // Reject wildcards and subject delimiters so Kubernetes bindings remain strictly pinned.
  if (valid.includes('*') || valid.includes(':')) {
    throw new Error(`Invalid Fused ${label}: must not contain "*" or ":"`);
  }
  return valid;
}

/**
 * Build a Kubernetes projected ServiceAccount OIDC trust binding.
 *
 * Strictly pins BOTH `["kubernetes.io", "namespace"]` and `["kubernetes.io", "serviceaccount", "name"]`
 * with zero wildcards to block cross-pod impersonation within a cluster.
 */
function k8sTrust(options: K8sTrustOptions): GrantTrustBinding {
  // Reject missing or non-plain options bags upfront.
  if (!isPlainObject(options)) {
    throw new Error('trust.k8s() requires an options object');
  }
  assertAllowedObjectKeys(options, ALLOWED_K8S_TRUST_KEYS, 'trust.k8s()');
  const name = validateBoundedText(options.name, MAX_IDENTIFIER_LENGTH, 'trust binding name', false);
  const provider = validateBoundedText(options.provider, MAX_IDENTIFIER_LENGTH, 'trust provider', true);
  const namespace = validateK8sSegment(options.namespace, 'trust.k8s namespace');
  const serviceAccount = validateK8sSegment(options.serviceAccount, 'trust.k8s serviceAccount');

  const rules: GrantClaimRule[] = [
    Object.freeze({ path: Object.freeze(['kubernetes.io', 'namespace']), op: 'eq', value: namespace }),
    Object.freeze({ path: Object.freeze(['kubernetes.io', 'serviceaccount', 'name']), op: 'eq', value: serviceAccount }),
  ];
  return finalizeTrustBinding(name, provider, rules, buildTrustActorFields(options));
}

/**
 * Build a GCP Workload Identity OIDC trust binding.
 *
 * Defaults `provider` to `"gcp"`, requires `sub` or `email`, and automatically appends
 * `{ claim: "email_verified", op: "eq", value: true }` whenever `email` is pinned.
 */
function gcpTrust(options: GcpTrustOptions): GrantTrustBinding {
  // Reject missing or non-plain options bags upfront.
  if (!isPlainObject(options)) {
    throw new Error('trust.gcp() requires an options object');
  }
  assertAllowedObjectKeys(options, ALLOWED_GCP_TRUST_KEYS, 'trust.gcp()');
  const name = validateBoundedText(options.name, MAX_IDENTIFIER_LENGTH, 'trust binding name', false);
  const provider =
    options.provider !== undefined
      ? validateBoundedText(options.provider, MAX_IDENTIFIER_LENGTH, 'trust provider', true)
      : 'gcp';

  const rules: GrantClaimRule[] = [];
  // Pin immutable Google Service Account unique subject ID when supplied.
  if (options.sub !== undefined) {
    const sub = validateBoundedText(options.sub, MAX_IDENTIFIER_LENGTH, 'trust.gcp sub', true);
    rules.push(Object.freeze({ claim: 'sub', op: 'eq', value: sub }));
  }
  // Pin Google Service Account email together with strict boolean `email_verified === true`.
  if (options.email !== undefined) {
    const email = validateBoundedText(options.email, MAX_IDENTIFIER_LENGTH, 'trust.gcp email', true);
    rules.push(Object.freeze({ claim: 'email', op: 'eq', value: email }));
    rules.push(Object.freeze({ claim: 'email_verified', op: 'eq', value: true }));
  }
  // Enforce Engine's GCP anti-confused-deputy requirement (sub OR verified email).
  if (rules.length === 0) {
    throw new Error('trust.gcp() requires at least one of sub or email');
  }
  return finalizeTrustBinding(name, provider, rules, buildTrustActorFields(options));
}

/** Convert an optional convenience `claims` record into exact `eq` `GrantClaimRule` entries. */
function compileConvenienceClaims(rawClaims: unknown): GrantClaimRule[] {
  // Omit convenience rules when `claims` is not provided.
  if (rawClaims === undefined) {
    return [];
  }
  // Reject non-plain objects or symbol keys on `claims`.
  if (!isPlainObject(rawClaims) || Object.getOwnPropertySymbols(rawClaims).length > 0) {
    throw new Error('trust.oidc() claims must be a plain object');
  }
  const rules: GrantClaimRule[] = [];
  for (const [claimKey, rawVal] of Object.entries(rawClaims)) {
    const claim = validateBoundedText(claimKey, MAX_IDENTIFIER_LENGTH, 'claim name', false);
    const value = validateClaimScalar(rawVal, `claim "${claim}"`);
    rules.push(Object.freeze({ claim, op: 'eq', value }));
  }
  return rules;
}

/** Validate an optional array of raw `GrantClaimRule` items within the 32-rule cap. */
function validateClaimRuleArray(rawRules: unknown, label: string): GrantClaimRule[] {
  // Omit raw rules when not supplied.
  if (rawRules === undefined) {
    return [];
  }
  // Enforce array type and Engine's 32-rule ceiling.
  if (!Array.isArray(rawRules) || rawRules.length > MAX_CLAIM_RULES) {
    throw new Error(`Fused ${label} must be an array of at most ${MAX_CLAIM_RULES} rules`);
  }
  return rawRules.map(validateClaimRule);
}

/**
 * Build a generic OIDC workload trust binding from convenience `claims` and/or raw `claimRules`.
 *
 * Enforces non-regex operators, strict JSON scalar typing, universal strong-identity pinning,
 * and Kubernetes namespace+serviceAccount guardrails fail-closed at call time.
 */
function oidcTrust(options: OidcTrustOptions): GrantTrustBinding {
  // Reject missing or non-plain options bags upfront.
  if (!isPlainObject(options)) {
    throw new Error('trust.oidc() requires an options object');
  }
  assertAllowedObjectKeys(options, ALLOWED_OIDC_TRUST_KEYS, 'trust.oidc()');
  const name = validateBoundedText(options.name, MAX_IDENTIFIER_LENGTH, 'trust binding name', false);
  const provider = validateBoundedText(options.provider, MAX_IDENTIFIER_LENGTH, 'trust provider', true);

  const claimRules = [
    ...compileConvenienceClaims(options.claims),
    ...validateClaimRuleArray(options.claimRules, 'claimRules'),
  ];
  // Require 1..32 claim predicates on every OIDC trust binding.
  if (claimRules.length === 0 || claimRules.length > MAX_CLAIM_RULES) {
    throw new Error(`trust.oidc() requires between 1 and ${MAX_CLAIM_RULES} claim rules`);
  }
  // Enforce Engine's universal anti-confused-deputy baseline at authoring time.
  if (!hasStrongIdentityConstraint(claimRules)) {
    throw new Error('trust.oidc() must constrain at least one strong identity claim (such as sub, oid, azp, or email)');
  }
  enforceKubernetesGuardrails(claimRules);

  const actorClaimRules = validateClaimRuleArray(options.actorClaimRules, 'actorClaimRules');
  return finalizeTrustBinding(name, provider, claimRules, buildTrustActorFields(options), actorClaimRules);
}

/** Ergonomic anti-confused-deputy OIDC workload trust builders for `grant(...)`. */
export const trust = Object.freeze({
  github: githubTrust,
  k8s: k8sTrust,
  gcp: gcpTrust,
  oidc: oidcTrust,
});

/** Validate one `GrantTrustBinding` item passed into `grant(..., { trust })`. */
function validateGrantTrustBinding(raw: unknown): GrantTrustBinding {
  // Reject non-objects and unknown keys so malformed bindings never enter a Grant definition.
  if (!isPlainObject(raw)) {
    throw new Error('Invalid Fused grant trust binding');
  }
  assertAllowedObjectKeys(raw, ALLOWED_TRUST_BINDING_KEYS, 'Fused grant trust binding');
  // Require the canonical trust binding discriminator produced by `trust.*` builders.
  if (raw.kind !== 'grant_trust_binding') {
    throw new Error('Fused grant trust entries must be created with trust.* builders');
  }
  const name = validateBoundedText(raw.name, MAX_IDENTIFIER_LENGTH, 'trust binding name', false);
  const provider = validateBoundedText(raw.provider, MAX_IDENTIFIER_LENGTH, 'trust provider', true);
  const claimRules = validateClaimRuleArray(raw.claimRules, 'claimRules');
  // Require at least one valid strong-identity claim rule even on hand-constructed binding objects.
  if (claimRules.length === 0 || !hasStrongIdentityConstraint(claimRules)) {
    throw new Error('Fused grant trust binding must constrain at least one strong identity claim');
  }
  enforceKubernetesGuardrails(claimRules);
  const actorClaimRules = validateClaimRuleArray(raw.actorClaimRules, 'actorClaimRules');

  const actorFields: Record<string, unknown> = {};
  // Re-validate optional actor fields defensively against hand-mutated objects.
  if (raw.actorProvider !== undefined) {
    actorFields.actorProvider = validateBoundedText(raw.actorProvider, MAX_IDENTIFIER_LENGTH, 'trust actorProvider', true);
  }
  if (raw.actorAudience !== undefined) {
    actorFields.actorAudience = validateBoundedText(raw.actorAudience, MAX_AUDIENCE_LENGTH, 'trust actorAudience', true);
  }
  if (raw.actorClaimKey !== undefined) {
    actorFields.actorClaimKey = validateBoundedText(raw.actorClaimKey, MAX_IDENTIFIER_LENGTH, 'trust actorClaimKey', true);
  }
  if (raw.maxTtlSec !== undefined) {
    actorFields.maxTtlSec = parseDurationSeconds(raw.maxTtlSec, 'trust maxTtlSec', MIN_GRANT_TTL_SEC, MAX_GRANT_TTL_SEC);
  }
  return finalizeTrustBinding(name, provider, claimRules, actorFields, actorClaimRules);
}

/** Validate the optional `trust` array on a Grant definition and reject duplicate binding names. */
function validateTrustBindingsList(raw: unknown): readonly GrantTrustBinding[] | undefined {
  // Omit trust bindings when none are attached to the Grant definition.
  if (raw === undefined) {
    return undefined;
  }
  // Enforce array type and bounded trust binding count.
  if (!Array.isArray(raw) || raw.length > MAX_TRUST_BINDINGS) {
    throw new Error(`Fused grant trust must be an array of at most ${MAX_TRUST_BINDINGS} bindings`);
  }
  const seenNames = new Set<string>();
  const validated: GrantTrustBinding[] = [];
  for (const item of raw) {
    const binding = validateGrantTrustBinding(item);
    // Trust binding names must be unique per Grant to match Engine's DB uniqueness constraint.
    if (seenNames.has(binding.name)) {
      throw new Error(`Duplicate Fused grant trust binding name: "${binding.name}"`);
    }
    seenNames.add(binding.name);
    validated.push(binding);
  }
  return Object.freeze(validated);
}

/** Validate and normalize the optional TTL policy fields on a Grant definition. */
function validateGrantTtls(config: Record<string, unknown>): {
  readonly defaultTtlSec?: number;
  readonly maxTtlSec?: number;
  readonly maxChildTtlSec?: number;
} {
  const defaultTtlSec =
    config.defaultTtl !== undefined
      ? parseDurationSeconds(config.defaultTtl, 'grant defaultTtl', MIN_GRANT_TTL_SEC, MAX_GRANT_TTL_SEC)
      : undefined;
  const maxTtlSec =
    config.maxTtl !== undefined
      ? parseDurationSeconds(config.maxTtl, 'grant maxTtl', MIN_GRANT_TTL_SEC, MAX_GRANT_TTL_SEC)
      : undefined;
  const maxChildTtlSec =
    config.maxChildTtl !== undefined
      ? parseDurationSeconds(config.maxChildTtl, 'grant maxChildTtl', 1, MAX_GRANT_TTL_SEC)
      : undefined;

  // Reject inverted default/max TTLs locally before deployment.
  if (defaultTtlSec !== undefined && maxTtlSec !== undefined && defaultTtlSec > maxTtlSec) {
    throw new Error('Fused grant defaultTtl cannot exceed maxTtl');
  }
  // Reject delegated child TTLs that exceed the Grant's maximum lifetime.
  if (maxChildTtlSec !== undefined && maxTtlSec !== undefined && maxChildTtlSec > maxTtlSec) {
    throw new Error('Fused grant maxChildTtl cannot exceed maxTtl');
  }
  const result: Record<string, number> = {};
  // Include only explicitly configured TTL keys so definitions remain minimal.
  if (defaultTtlSec !== undefined) {
    result.defaultTtlSec = defaultTtlSec;
  }
  if (maxTtlSec !== undefined) {
    result.maxTtlSec = maxTtlSec;
  }
  if (maxChildTtlSec !== undefined) {
    result.maxChildTtlSec = maxChildTtlSec;
  }
  return result;
}

/** Assign an optional property onto a target record only when its value is defined. */
function setIfDefined(target: Record<string, unknown>, key: string, value: unknown): void {
  // Omit undefined optional keys so serialized Grant JSON stays canonical and concise.
  if (value !== undefined) {
    target[key] = value;
  }
}

/**
 * Declare a secret-free, team-approvable Fused Execution Grant with optional OIDC workload trust bindings.
 *
 * Validates all scope, TTL, transport, mode, quota, and anti-confused-deputy invariants fail-closed
 * at call time and returns a deeply frozen, JSON-serializable `GrantDefinition`.
 */
export function grant<TCatalog = FusedCatalog>(
  name: string,
  config: GrantDefinitionConfig<TCatalog>,
): GrantDefinition {
  const validName = validateGrantIdentifier(name);
  // Require a plain configuration object before inspecting grant fields.
  if (!isPlainObject(config)) {
    throw new Error('grant() requires a configuration object');
  }
  assertAllowedObjectKeys(config, ALLOWED_GRANT_CONFIG_KEYS, 'grant()');

  // Freeze validated operation grants when declared; omission is checked alongside events below.
  const allow =
    config.allow === undefined
      ? undefined
      : Object.freeze(validateAllowOperationList(config.allow, 'grant allow', MAX_ALLOW_ENTRIES));
  const events = validateScopeList(config.events, 'grant events');
  // Fail closed when a Grant authorizes neither operations nor webhook events.
  if ((allow?.length ?? 0) === 0 && (events?.length ?? 0) === 0) {
    throw new Error('grant() requires at least one allow operation or events entry');
  }

  const out: Record<string, unknown> = {
    kind: 'execution_grant',
    name: validName,
  };
  setIfDefined(out, 'ownerTeam', validateOptionalOwnerTeam(config.ownerTeam));
  setIfDefined(
    out,
    'bucket',
    config.bucket !== undefined ? validateBoundedText(config.bucket, MAX_IDENTIFIER_LENGTH, 'grant bucket', true) : undefined,
  );
  setIfDefined(out, 'serviceBuckets', validateStringMap(config.serviceBuckets, 'grant serviceBuckets'));
  setIfDefined(out, 'webhookBuckets', validateStringMap(config.webhookBuckets, 'grant webhookBuckets'));
  setIfDefined(out, 'allow', allow);
  setIfDefined(out, 'events', events);
  setIfDefined(out, 'transports', validateGrantTransports(config.transports));
  setIfDefined(out, 'versionPins', validateStringMap(config.versionPins, 'grant versionPins'));
  setIfDefined(out, 'bindingMode', validateClosedEnum<GrantBindingMode>(config.bindingMode, ALLOWED_BINDING_MODES, 'grant bindingMode'));
  setIfDefined(out, 'actorMode', validateClosedEnum<GrantActorMode>(config.actorMode, ALLOWED_ACTOR_MODES, 'grant actorMode'));

  const ttls = validateGrantTtls(config);
  setIfDefined(out, 'defaultTtlSec', ttls.defaultTtlSec);
  setIfDefined(out, 'maxTtlSec', ttls.maxTtlSec);
  setIfDefined(out, 'capTtlToSubjectExp', validateOptionalBoolean(config.capTtlToSubjectExp, 'grant capTtlToSubjectExp'));
  setIfDefined(out, 'allowStaticTokens', validateOptionalBoolean(config.allowStaticTokens, 'grant allowStaticTokens'));
  setIfDefined(out, 'allowDeveloperMint', validateOptionalBoolean(config.allowDeveloperMint, 'grant allowDeveloperMint'));
  setIfDefined(out, 'canDelegate', validateOptionalBoolean(config.canDelegate, 'grant canDelegate'));
  setIfDefined(out, 'maxChildTtlSec', ttls.maxChildTtlSec);
  setIfDefined(out, 'rateLimitRpm', validateOptionalPositiveInt32(config.rateLimitRpm, 'grant rateLimitRpm'));
  setIfDefined(out, 'concurrencyLimit', validateOptionalPositiveInt32(config.concurrencyLimit, 'grant concurrencyLimit'));
  setIfDefined(out, 'trust', validateTrustBindingsList(config.trust));

  return Object.freeze(out as unknown as GrantDefinition);
}
