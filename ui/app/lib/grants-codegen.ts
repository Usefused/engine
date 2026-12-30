import type {
  ExecutionGrant,
  ExecutionTokenSummary,
  GrantApprovalDecisionRequest,
  GrantOIDCBinding,
  GrantServiceApproval,
  OIDCClaimRule,
} from "./api.ts";

export interface GrantCodegenOptions {
  bucketNamesById?: Record<string, string>;
  teamSlugsById?: Record<string, string>;
}

export type StaticTokenCodegenInput = Pick<
  ExecutionTokenSummary,
  | "name"
  | "allow"
  | "allowed_operations"
  | "events"
  | "allowed_events"
  | "transports"
  | "allowed_transports"
  | "rate_limit_rpm"
  | "concurrency_limit"
  | "can_delegate"
  | "expires_at"
  | "created_at"
> & {
  expires_in?: number;
};

const GITHUB_ACTIONS_ISSUER = "https://token.actions.githubusercontent.com";
const GCP_OIDC_ISSUER = "https://accounts.google.com";
const DEFAULT_GRANT_TTL_SEC = 600;
const DEFAULT_GRANT_MAX_TTL_SEC = 900;

/** Safely wraps any string in POSIX single quotes so shell metacharacters can never execute. */
export function shellSingleQuote(value: string): string {
  // Replace embedded single quotes using the standard POSIX close-escape-reopen sequence.
  return `'${value.replace(/'/g, "'\\''")}'`;
}

/** Formats a positive whole-second duration as a concise Go/Fused duration literal (e.g. 15m, 1h, 90s). */
export function formatGrantDuration(seconds: number): string {
  // Reject non-positive or non-finite values defensively by clamping to 0s.
  if (!Number.isFinite(seconds) || seconds <= 0) return "0s";
  const rounded = Math.round(seconds);
  // Prefer whole hours when evenly divisible so exported configs stay human-readable.
  if (rounded % 3600 === 0) return `${rounded / 3600}h`;
  // Prefer whole minutes when evenly divisible for common TTLs like 600s -> 10m.
  if (rounded % 60 === 0) return `${rounded / 60}m`;
  return `${rounded}s`;
}

/** Derives a safe repository file path for exporting a Grant as TypeScript code. */
export function suggestGrantFilename(grantName: string): string {
  const cleaned = grantName
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9._-]+/g, "-")
    .replace(/^-+|-+$/g, "");
  // Fall back to a stable generic name when the input contains no safe filename characters.
  return `fused/grants/${cleaned || "grant"}.ts`;
}

/** Resolves a bucket UUID to its workspace display name when known, falling back to the raw UUID. */
function resolveBucketRef(
  bucketId: string,
  options?: GrantCodegenOptions
): string {
  return options?.bucketNamesById?.[bucketId] || bucketId;
}

/** Resolves an owner team UUID to its team slug when known, falling back to the raw UUID. */
function resolveTeamRef(teamId: string, options?: GrantCodegenOptions): string {
  return options?.teamSlugsById?.[teamId] || teamId;
}

/** Reports whether the transport list equals Engine's default ["runtime", "mcp"] pair. */
function isDefaultGrantTransports(transports: readonly string[]): boolean {
  // Match exact length and elements independent of order so explicit overrides are always preserved.
  return (
    transports.length === 2 &&
    transports.includes("runtime") &&
    transports.includes("mcp")
  );
}

/** Appends sorted key=value repeatable CLI flags for bucket or version-pin maps. */
function appendKeyValueFlags(
  parts: string[],
  flag: string,
  record: Record<string, string> | undefined,
  transformValue?: (value: string) => string
): void {
  // Skip absent or empty maps to keep generated commands concise.
  if (!record) return;
  const entries = Object.entries(record).sort(([a], [b]) => a.localeCompare(b));
  for (const [key, value] of entries) {
    const resolved = transformValue ? transformValue(value) : value;
    parts.push(`${flag} ${shellSingleQuote(`${key}=${resolved}`)}`);
  }
}

/** Appends repeatable scalar CLI flags (such as --allow, --event, or --transport). */
function appendRepeatedFlags(
  parts: string[],
  flag: string,
  values: readonly string[] | undefined
): void {
  // Skip absent or empty lists so omitted capabilities do not emit blank flags.
  if (!values || values.length === 0) return;
  for (const item of values) {
    parts.push(`${flag} ${shellSingleQuote(item)}`);
  }
}

/** Appends optional numeric quota flags and boolean opt-in flags onto `fused-cli grant create`. */
function appendGrantQuotaAndToggleCLIFlags(
  parts: string[],
  grant: ExecutionGrant
): void {
  // Include optional numeric rate and concurrency ceilings when configured.
  if (grant.rate_limit_rpm && grant.rate_limit_rpm > 0) {
    parts.push(`--rate-limit-rpm ${grant.rate_limit_rpm}`);
  }
  if (grant.concurrency_limit && grant.concurrency_limit > 0) {
    parts.push(`--concurrency-limit ${grant.concurrency_limit}`);
  }
  // Emit explicit boolean opt-ins matching Engine's fail-closed defaults.
  if (grant.allow_static_tokens) parts.push("--allow-static-tokens");
  if (grant.allow_developer_mint) parts.push("--allow-developer-mint");
  if (grant.can_delegate) parts.push("--can-delegate");
}

/** Appends TTL, quota, actor-mode, and boolean capability flags for `fused-cli grant create`. */
function appendGrantPolicyCLIFlags(
  parts: string[],
  grant: ExecutionGrant
): void {
  // Emit actor-mode only when elevated above Engine's default "none".
  if (grant.actor_mode && grant.actor_mode !== "none") {
    parts.push(`--actor-mode ${shellSingleQuote(grant.actor_mode)}`);
  }
  // Emit default TTL when explicitly customized from Engine's 10m baseline.
  if (grant.default_ttl_sec && grant.default_ttl_sec !== DEFAULT_GRANT_TTL_SEC) {
    parts.push(
      `--default-ttl ${shellSingleQuote(formatGrantDuration(grant.default_ttl_sec))}`
    );
  }
  // Emit max TTL when explicitly customized from Engine's 15m baseline.
  if (grant.max_ttl_sec && grant.max_ttl_sec !== DEFAULT_GRANT_MAX_TTL_SEC) {
    parts.push(
      `--max-ttl ${shellSingleQuote(formatGrantDuration(grant.max_ttl_sec))}`
    );
  }
  appendGrantQuotaAndToggleCLIFlags(parts, grant);
}

/** Formats a single `fused-cli grant create` command with shell-safe single-quoted arguments. */
function buildGrantCreateCommand(
  grant: ExecutionGrant,
  options?: GrantCodegenOptions
): string {
  const parts = [`fused-cli grant create ${shellSingleQuote(grant.name)}`];
  // Attach owning team when the Grant is team-scoped.
  if (grant.owner_team_id) {
    parts.push(
      `--owner-team ${shellSingleQuote(resolveTeamRef(grant.owner_team_id, options))}`
    );
  }
  // Attach default bucket reference when configured.
  if (grant.default_bucket_id) {
    parts.push(
      `--bucket ${shellSingleQuote(resolveBucketRef(grant.default_bucket_id, options))}`
    );
  }
  appendKeyValueFlags(parts, "--service-bucket", grant.service_buckets, (id) =>
    resolveBucketRef(id, options)
  );
  appendKeyValueFlags(parts, "--webhook-bucket", grant.webhook_buckets, (id) =>
    resolveBucketRef(id, options)
  );
  appendRepeatedFlags(parts, "--allow", grant.allowed_operations);
  appendRepeatedFlags(parts, "--event", grant.allowed_events);
  // Emit transport flags whenever transports diverge from Engine's default runtime+mcp set.
  if (
    grant.allowed_transports.length > 0 &&
    !isDefaultGrantTransports(grant.allowed_transports)
  ) {
    appendRepeatedFlags(parts, "--transport", grant.allowed_transports);
  }
  appendKeyValueFlags(parts, "--version-pin", grant.version_pins);
  appendGrantPolicyCLIFlags(parts, grant);
  return parts.join(" \\\n  ");
}

/** Reports whether all claim rules can be expressed losslessly via repeatable `--claim key=val` flags. */
function areSimpleEqStringRules(rules: readonly OIDCClaimRule[]): boolean {
  // Require at least one rule and ensure every rule is a top-level string eq without '=' in its key.
  return (
    rules.length > 0 &&
    rules.every(
      (rule) =>
        rule.op === "eq" &&
        typeof rule.claim === "string" &&
        rule.claim.length > 0 &&
        !rule.claim.includes("=") &&
        (!rule.path || rule.path.length === 0) &&
        typeof rule.value === "string"
    )
  );
}

/** Appends optional end-user actor IdP CLI flags onto `fused-cli grant bind-oidc`. */
function appendBindOIDCActorFlags(
  parts: string[],
  binding: GrantOIDCBinding
): void {
  // Forward optional end-user actor IdP verification settings when present.
  const actorProvider = binding.actor_provider_name || binding.actor_provider_id;
  if (actorProvider) {
    parts.push(`--actor-provider ${shellSingleQuote(actorProvider)}`);
  }
  if (binding.actor_expected_audience) {
    parts.push(
      `--actor-audience ${shellSingleQuote(binding.actor_expected_audience)}`
    );
  }
  if (
    binding.actor_end_user_ref_claim &&
    binding.actor_end_user_ref_claim !== "sub"
  ) {
    parts.push(
      `--actor-claim-key ${shellSingleQuote(binding.actor_end_user_ref_claim)}`
    );
  }
}

/** Formats one `fused-cli grant bind-oidc` command for a single Grant OIDC trust binding. */
function buildBindOIDCCommand(
  grantName: string,
  binding: GrantOIDCBinding
): string {
  const providerRef = binding.provider_name || binding.oidc_provider_id;
  const parts = [
    `fused-cli grant bind-oidc ${shellSingleQuote(grantName)}`,
    `--name ${shellSingleQuote(binding.name)}`,
    `--provider ${shellSingleQuote(providerRef)}`,
  ];
  // Use ergonomic --claim flags for simple top-level string equality rules; otherwise preserve exact JSON rules.
  const rules = binding.claim_rules ?? [];
  if (areSimpleEqStringRules(rules)) {
    for (const rule of rules) {
      parts.push(
        `--claim ${shellSingleQuote(`${rule.claim}=${String(rule.value)}`)}`
      );
    }
  } else if (rules.length > 0) {
    parts.push(
      `--claim-rules-json ${shellSingleQuote(JSON.stringify(rules))}`
    );
  }
  appendBindOIDCActorFlags(parts, binding);
  return parts.join(" \\\n  ");
}

/** Generates shell-safely single-quoted `fused-cli grant create` and `bind-oidc` commands for a Grant. */
export function generateGrantCLICommands(
  grant: ExecutionGrant,
  options?: GrantCodegenOptions
): string {
  const commands = [buildGrantCreateCommand(grant, options)];
  // Append one bind-oidc command per configured OIDC workload trust binding.
  for (const binding of grant.oidc_bindings || []) {
    commands.push(buildBindOIDCCommand(grant.name, binding));
  }
  return commands.join("\n\n");
}

/** Formats a TypeScript string-to-string object literal block with deterministic sorted keys. */
function formatTsStringMap(
  record: Record<string, string>,
  indent: string,
  transformValue?: (value: string) => string
): string {
  const entries = Object.entries(record).sort(([a], [b]) => a.localeCompare(b));
  const innerIndent = `${indent}  `;
  const lines = entries.map(([key, value]) => {
    const resolved = transformValue ? transformValue(value) : value;
    return `${innerIndent}${JSON.stringify(key)}: ${JSON.stringify(resolved)},`;
  });
  return `{\n${lines.join("\n")}\n${indent}}`;
}

/** Formats a TypeScript string array literal cleanly across lines. */
function formatTsStringArray(items: readonly string[], indent: string): string {
  const innerIndent = `${indent}  `;
  const lines = items.map((item) => `${innerIndent}${JSON.stringify(item)},`);
  return `[\n${lines.join("\n")}\n${indent}]`;
}

/** Appends shared optional actor, maxTtl, and disabled-state fields onto a `trust.*({...})` property list. */
function appendTrustActorProps(
  props: string[],
  binding: GrantOIDCBinding,
  indent: string
): void {
  const actorProvider = binding.actor_provider_name || binding.actor_provider_id;
  // Emit optional end-user actor provider and claim overrides only when explicitly set.
  if (actorProvider) {
    props.push(`${indent}actorProvider: ${JSON.stringify(actorProvider)},`);
  }
  if (binding.actor_expected_audience) {
    props.push(
      `${indent}actorAudience: ${JSON.stringify(binding.actor_expected_audience)},`
    );
  }
  if (
    binding.actor_end_user_ref_claim &&
    binding.actor_end_user_ref_claim !== "sub"
  ) {
    props.push(
      `${indent}actorClaimKey: ${JSON.stringify(binding.actor_end_user_ref_claim)},`
    );
  }
  if (binding.max_ttl_override_sec && binding.max_ttl_override_sec > 0) {
    props.push(
      `${indent}maxTtl: ${JSON.stringify(formatGrantDuration(binding.max_ttl_override_sec))},`
    );
  }
  // Preserve explicitly disabled trust bindings so applying exported TS never silently re-enables them.
  if (binding.enabled === false) {
    props.push(`${indent}enabled: false,`);
  }
}

/** Maps a GitHub Actions claim name to its `trust.github()` option key, or returns null when unsupported. */
function githubClaimOptionKey(claim: string): string | null {
  // Match only the exact top-level claims synthesized by `@fused/runtime` `trust.github()`.
  switch (claim) {
    case "repository_owner_id":
      return "ownerId";
    case "repository_id":
      return "repoId";
    case "repository":
      return "repo";
    case "environment":
      return "env";
    case "ref":
      return "ref";
    case "job_workflow_ref":
      return "workflowRef";
    default:
      return null;
  }
}

/** Extracts a top-level string equality pair from a ClaimRule, or returns null for other shapes. */
function topLevelEqStringRule(
  rule: OIDCClaimRule
): { claim: string; value: string } | null {
  // Reject non-eq, nested path, or non-string rules immediately.
  if (
    rule.op !== "eq" ||
    typeof rule.claim !== "string" ||
    typeof rule.value !== "string" ||
    (rule.path && rule.path.length > 0)
  ) {
    return null;
  }
  return { claim: rule.claim, value: rule.value };
}

/** Reports whether a binding carries no custom actor claim rules and matches the supplied provider check. */
function isPresetEligible(
  binding: GrantOIDCBinding,
  issuer: string,
  providerName: string
): boolean {
  const hasCustomActorRules = (binding.actor_claim_rules ?? []).length > 0;
  // Fall back to trust.oidc when custom actor claim rules exist or issuer/name does not match the preset.
  if (hasCustomActorRules) return false;
  return (
    binding.provider_issuer === issuer || binding.provider_name === providerName
  );
}

/** Collects GitHub preset claim options into a key/value map, returning null if any rule is incompatible. */
function collectGitHubPresetOptions(
  rules: readonly OIDCClaimRule[]
): Record<string, string> | null {
  const matched: Record<string, string> = {};
  for (const rule of rules) {
    const pair = topLevelEqStringRule(rule);
    const key = pair ? githubClaimOptionKey(pair.claim) : null;
    // Reject duplicate keys or any predicate outside trust.github()'s lossless schema.
    if (!key || !pair || key in matched) return null;
    matched[key] = pair.value;
  }
  return matched;
}

/** Extracts `trust.github()` options when a binding matches GitHub Actions preset semantics losslessly. */
function matchGitHubTrustPreset(
  binding: GrantOIDCBinding
): Record<string, string> | null {
  if (!isPresetEligible(binding, GITHUB_ACTIONS_ISSUER, "github-actions")) {
    return null;
  }
  const matched = collectGitHubPresetOptions(binding.claim_rules ?? []);
  if (!matched) return null;
  const hasImmutableId = Boolean(matched.ownerId || matched.repoId);
  const hasScope = Boolean(matched.repo || matched.repoId || matched.workflowRef);
  // Enforce the same GitHub anti-confused-deputy invariant required by trust.github().
  return hasImmutableId && hasScope ? matched : null;
}

/** Attempts to format a binding as `trust.github({ ... })`. */
function tryFormatGitHubTrust(
  binding: GrantOIDCBinding,
  indent: string
): string | null {
  const matched = matchGitHubTrustPreset(binding);
  // Defer to other trust builders when rules do not match the GitHub preset.
  if (!matched) return null;
  const inner = `${indent}  `;
  const props = [`${inner}name: ${JSON.stringify(binding.name)},`];
  const providerRef = binding.provider_name || binding.oidc_provider_id;
  // Omit default "github-actions" provider name because trust.github() defaults to it.
  if (providerRef && providerRef !== "github-actions") {
    props.push(`${inner}provider: ${JSON.stringify(providerRef)},`);
  }
  const keyOrder = ["ownerId", "repoId", "repo", "env", "ref", "workflowRef"];
  for (const key of keyOrder) {
    if (matched[key]) {
      props.push(`${inner}${key}: ${JSON.stringify(matched[key])},`);
    }
  }
  appendTrustActorProps(props, binding, inner);
  return `${indent}trust.github({\n${props.join("\n")}\n${indent}}),`;
}

/** Compares a claim rule's nested path array against an expected exact tuple. */
function pathMatches(
  path: readonly string[] | undefined,
  expected: readonly string[]
): boolean {
  return (
    Array.isArray(path) &&
    path.length === expected.length &&
    expected.every((segment, index) => path[index] === segment)
  );
}

/** Extracts an exact string value for one nested `eq` path rule, or returns null when absent. */
function findExactPathStringRule(
  rules: readonly OIDCClaimRule[],
  expectedPath: readonly string[]
): string | null {
  const rule = rules.find((r) => pathMatches(r.path, expectedPath));
  if (!rule || rule.op !== "eq" || typeof rule.value !== "string") return null;
  return rule.value;
}

/** Extracts exact Kubernetes namespace and serviceAccount values from a 2-rule K8s binding. */
function matchK8sTrustPreset(
  binding: GrantOIDCBinding
): { namespace: string; serviceAccount: string } | null {
  const rules = binding.claim_rules ?? [];
  const hasCustomActorRules = (binding.actor_claim_rules ?? []).length > 0;
  // trust.k8s() requires exact namespace + serviceaccount path equality rules and no custom actor rules.
  if (rules.length !== 2 || hasCustomActorRules) return null;
  const namespace = findExactPathStringRule(rules, ["kubernetes.io", "namespace"]);
  const serviceAccount = findExactPathStringRule(rules, [
    "kubernetes.io",
    "serviceaccount",
    "name",
  ]);
  if (!namespace || !serviceAccount) return null;
  return { namespace, serviceAccount };
}

/** Attempts to format a Kubernetes projected ServiceAccount binding as `trust.k8s({ ... })`. */
function tryFormatK8sTrust(
  binding: GrantOIDCBinding,
  indent: string
): string | null {
  const matched = matchK8sTrustPreset(binding);
  if (!matched) return null;
  const inner = `${indent}  `;
  const providerRef = binding.provider_name || binding.oidc_provider_id;
  const props = [
    `${inner}name: ${JSON.stringify(binding.name)},`,
    `${inner}provider: ${JSON.stringify(providerRef)},`,
    `${inner}namespace: ${JSON.stringify(matched.namespace)},`,
    `${inner}serviceAccount: ${JSON.stringify(matched.serviceAccount)},`,
  ];
  appendTrustActorProps(props, binding, inner);
  return `${indent}trust.k8s({\n${props.join("\n")}\n${indent}}),`;
}

/** Reports whether a ClaimRule is the exact GCP email_verified === true predicate. */
function isEmailVerifiedTrueRule(rule: OIDCClaimRule): boolean {
  return (
    rule.op === "eq" &&
    rule.claim === "email_verified" &&
    rule.value === true &&
    (!rule.path || rule.path.length === 0)
  );
}

/** Classifies a single ClaimRule for `trust.gcp()` extraction, returning false when unsupported. */
function applyGcpClaimRule(
  rule: OIDCClaimRule,
  acc: { sub?: string; email?: string; emailVerified: boolean }
): boolean {
  const strPair = topLevelEqStringRule(rule);
  if (strPair?.claim === "sub" && !acc.sub) {
    acc.sub = strPair.value;
    return true;
  }
  if (strPair?.claim === "email" && !acc.email) {
    acc.email = strPair.value;
    return true;
  }
  // Match strict boolean email_verified === true paired with GCP email rules.
  if (isEmailVerifiedTrueRule(rule) && !acc.emailVerified) {
    acc.emailVerified = true;
    return true;
  }
  return false;
}

/** Extracts `trust.gcp()` options when a binding matches GCP Workload Identity rules losslessly. */
function matchGcpTrustPreset(
  binding: GrantOIDCBinding
): { sub?: string; email?: string } | null {
  if (!isPresetEligible(binding, GCP_OIDC_ISSUER, "gcp")) return null;
  const acc: { sub?: string; email?: string; emailVerified: boolean } = {
    emailVerified: false,
  };
  for (const rule of binding.claim_rules ?? []) {
    if (!applyGcpClaimRule(rule, acc)) return null;
  }
  // When email is pinned, trust.gcp() always pairs it with email_verified === true (never alone).
  if (Boolean(acc.email) !== acc.emailVerified) return null;
  if (!acc.sub && !acc.email) return null;
  return { sub: acc.sub, email: acc.email };
}

/** Attempts to format a binding as `trust.gcp({ ... })`. */
function tryFormatGcpTrust(
  binding: GrantOIDCBinding,
  indent: string
): string | null {
  const matched = matchGcpTrustPreset(binding);
  // Defer to trust.oidc when rules do not match the GCP preset.
  if (!matched) return null;
  const inner = `${indent}  `;
  const props = [`${inner}name: ${JSON.stringify(binding.name)},`];
  const providerRef = binding.provider_name || binding.oidc_provider_id;
  // Omit default "gcp" provider name because trust.gcp() defaults to it.
  if (providerRef && providerRef !== "gcp") {
    props.push(`${inner}provider: ${JSON.stringify(providerRef)},`);
  }
  if (matched.sub) props.push(`${inner}sub: ${JSON.stringify(matched.sub)},`);
  if (matched.email) props.push(`${inner}email: ${JSON.stringify(matched.email)},`);
  appendTrustActorProps(props, binding, inner);
  return `${indent}trust.gcp({\n${props.join("\n")}\n${indent}}),`;
}

/** Reports whether rules can be represented losslessly as a flat `claims: { ... }` record. */
function canUseConvenienceClaims(rules: readonly OIDCClaimRule[]): boolean {
  const seen = new Set<string>();
  // Require at least one rule and ensure every rule is a distinct top-level eq scalar.
  if (rules.length === 0) return false;
  for (const rule of rules) {
    if (
      rule.op !== "eq" ||
      typeof rule.claim !== "string" ||
      rule.claim.length === 0 ||
      (rule.path && rule.path.length > 0) ||
      rule.value === undefined ||
      seen.has(rule.claim)
    ) {
      return false;
    }
    seen.add(rule.claim);
  }
  return true;
}

/** Formats one raw `OIDCClaimRule` object as inline TypeScript object syntax. */
function formatTsClaimRule(rule: OIDCClaimRule): string {
  const fields: string[] = [];
  // Preserve mutually exclusive claim vs nested path target.
  if (rule.claim !== undefined) {
    fields.push(`claim: ${JSON.stringify(rule.claim)}`);
  } else if (rule.path !== undefined) {
    fields.push(`path: ${JSON.stringify(rule.path)}`);
  }
  fields.push(`op: ${JSON.stringify(rule.op)}`);
  // Include operand field matching the operator contract.
  if (rule.value !== undefined) {
    fields.push(`value: ${JSON.stringify(rule.value)}`);
  }
  if (rule.values !== undefined) {
    fields.push(`values: ${JSON.stringify(rule.values)}`);
  }
  return `{ ${fields.join(", ")} }`;
}

/** Formats a generic OIDC trust binding using `trust.oidc({ ... })`. */
function formatGenericOidcTrust(
  binding: GrantOIDCBinding,
  indent: string
): string {
  const inner = `${indent}  `;
  const nested = `${inner}  `;
  const providerRef = binding.provider_name || binding.oidc_provider_id;
  const props = [
    `${inner}name: ${JSON.stringify(binding.name)},`,
    `${inner}provider: ${JSON.stringify(providerRef)},`,
  ];
  // Prefer compact `claims: { ... }` for simple top-level eq pins; use `claimRules` for rich operators/paths.
  if (canUseConvenienceClaims(binding.claim_rules)) {
    const claimLines = binding.claim_rules.map(
      (rule) => `${nested}${JSON.stringify(rule.claim)}: ${JSON.stringify(rule.value)},`
    );
    props.push(`${inner}claims: {\n${claimLines.join("\n")}\n${inner}},`);
  } else {
    const ruleLines = binding.claim_rules.map(
      (rule) => `${nested}${formatTsClaimRule(rule)},`
    );
    props.push(`${inner}claimRules: [\n${ruleLines.join("\n")}\n${inner}],`);
  }
  // Preserve optional actor claim predicates when configured on the binding.
  if (binding.actor_claim_rules && binding.actor_claim_rules.length > 0) {
    const actorLines = binding.actor_claim_rules.map(
      (rule) => `${nested}${formatTsClaimRule(rule)},`
    );
    props.push(`${inner}actorClaimRules: [\n${actorLines.join("\n")}\n${inner}],`);
  }
  appendTrustActorProps(props, binding, inner);
  return `${indent}trust.oidc({\n${props.join("\n")}\n${indent}}),`;
}

/** Reconstructs the cleanest `@fused/runtime` `trust.*` builder call for an OIDC binding. */
function formatTrustBindingTs(
  binding: GrantOIDCBinding,
  indent: string
): string {
  return (
    tryFormatGitHubTrust(binding, indent) ??
    tryFormatK8sTrust(binding, indent) ??
    tryFormatGcpTrust(binding, indent) ??
    formatGenericOidcTrust(binding, indent)
  );
}

/** Appends team ownership and bucket binding properties onto `grant(name, { ... })`. */
function appendGrantBucketTsProps(
  props: string[],
  grant: ExecutionGrant,
  options?: GrantCodegenOptions
): void {
  // Include team ownership and bucket bindings when configured.
  if (grant.owner_team_id) {
    props.push(
      `  ownerTeam: ${JSON.stringify(resolveTeamRef(grant.owner_team_id, options))},`
    );
  }
  if (grant.default_bucket_id) {
    props.push(
      `  bucket: ${JSON.stringify(resolveBucketRef(grant.default_bucket_id, options))},`
    );
  }
  if (Object.keys(grant.service_buckets || {}).length > 0) {
    props.push(
      `  serviceBuckets: ${formatTsStringMap(grant.service_buckets, "  ", (id) => resolveBucketRef(id, options))},`
    );
  }
  if (Object.keys(grant.webhook_buckets || {}).length > 0) {
    props.push(
      `  webhookBuckets: ${formatTsStringMap(grant.webhook_buckets, "  ", (id) => resolveBucketRef(id, options))},`
    );
  }
}

/** Appends bucket and scope properties onto the `grant(name, { ... })` TypeScript options array. */
function appendGrantScopeTsProps(
  props: string[],
  grant: ExecutionGrant,
  options?: GrantCodegenOptions
): void {
  appendGrantBucketTsProps(props, grant, options);
  if (grant.allowed_operations.length > 0) {
    props.push(`  allow: ${formatTsStringArray(grant.allowed_operations, "  ")},`);
  }
  if (grant.allowed_events.length > 0) {
    props.push(`  events: ${formatTsStringArray(grant.allowed_events, "  ")},`);
  }
  if (
    grant.allowed_transports.length > 0 &&
    !isDefaultGrantTransports(grant.allowed_transports)
  ) {
    props.push(
      `  transports: ${formatTsStringArray(grant.allowed_transports, "  ")},`
    );
  }
  if (Object.keys(grant.version_pins || {}).length > 0) {
    props.push(
      `  versionPins: ${formatTsStringMap(grant.version_pins, "  ")},`
    );
  }
}

/** Appends numeric quota and child-TTL properties onto `grant(name, { ... })`. */
function appendGrantQuotaTsProps(props: string[], grant: ExecutionGrant): void {
  if (grant.max_child_ttl_sec && grant.max_child_ttl_sec > 0) {
    props.push(
      `  maxChildTtl: ${JSON.stringify(formatGrantDuration(grant.max_child_ttl_sec))},`
    );
  }
  if (grant.rate_limit_rpm && grant.rate_limit_rpm > 0) {
    props.push(`  rateLimitRpm: ${grant.rate_limit_rpm},`);
  }
  if (grant.concurrency_limit && grant.concurrency_limit > 0) {
    props.push(`  concurrencyLimit: ${grant.concurrency_limit},`);
  }
}

/** Appends boolean toggles and quota properties onto `grant(name, { ... })`. */
function appendGrantCapabilityTsProps(
  props: string[],
  grant: ExecutionGrant
): void {
  // Engine defaults cap_ttl_to_subject_exp to true, so emit only when explicitly opted out.
  if (grant.cap_ttl_to_subject_exp === false) {
    props.push("  capTtlToSubjectExp: false,");
  }
  if (grant.allow_static_tokens) props.push("  allowStaticTokens: true,");
  if (grant.allow_developer_mint) props.push("  allowDeveloperMint: true,");
  if (grant.can_delegate) props.push("  canDelegate: true,");
  appendGrantQuotaTsProps(props, grant);
}

/** Appends policy, TTL, quota, and delegation properties onto the `grant(...)` TypeScript options array. */
function appendGrantPolicyTsProps(
  props: string[],
  grant: ExecutionGrant
): void {
  // Emit non-default binding and actor modes explicitly.
  if (grant.binding_mode && grant.binding_mode !== "dynamic") {
    props.push(`  bindingMode: ${JSON.stringify(grant.binding_mode)},`);
  }
  if (grant.actor_mode && grant.actor_mode !== "none") {
    props.push(`  actorMode: ${JSON.stringify(grant.actor_mode)},`);
  }
  // Emit TTLs as concise human-readable duration strings when customized.
  if (grant.default_ttl_sec && grant.default_ttl_sec !== DEFAULT_GRANT_TTL_SEC) {
    props.push(
      `  defaultTtl: ${JSON.stringify(formatGrantDuration(grant.default_ttl_sec))},`
    );
  }
  if (grant.max_ttl_sec && grant.max_ttl_sec !== DEFAULT_GRANT_MAX_TTL_SEC) {
    props.push(
      `  maxTtl: ${JSON.stringify(formatGrantDuration(grant.max_ttl_sec))},`
    );
  }
  appendGrantCapabilityTsProps(props, grant);
}

/** Generates a copy-pasteable `fused/grants/<name>.ts` module importing `{ grant, trust }` from `@fused/runtime`. */
export function generateGrantTypeScriptFile(
  grant: ExecutionGrant,
  options?: GrantCodegenOptions
): string {
  const bindings = grant.oidc_bindings || [];
  const imports = bindings.length > 0 ? "{ grant, trust }" : "{ grant }";
  const props: string[] = [];
  appendGrantScopeTsProps(props, grant, options);
  appendGrantPolicyTsProps(props, grant);
  // Emit trust bindings array only when at least one OIDC binding exists.
  if (bindings.length > 0) {
    const trustLines = bindings.map((binding) =>
      formatTrustBindingTs(binding, "    ")
    );
    props.push(`  trust: [\n${trustLines.join("\n")}\n  ],`);
  }
  return [
    `import ${imports} from "@fused/runtime";`,
    "",
    `export default grant(${JSON.stringify(grant.name)}, {`,
    ...props,
    "});",
    "",
  ].join("\n");
}

/** Resolves a static token's original lifetime in seconds for reproducible `--expires-in` CLI flags. */
function resolveStaticTokenLifetimeSec(
  token: StaticTokenCodegenInput
): number | null {
  // Prefer an explicit expires_in value when supplied directly by callers.
  if (typeof token.expires_in === "number" && token.expires_in > 0) {
    return Math.round(token.expires_in);
  }
  // Otherwise reconstruct the original duration from created_at -> expires_at when both timestamps parse cleanly.
  if (!token.expires_at || !token.created_at) return null;
  const createdMs = Date.parse(token.created_at);
  const expiresMs = Date.parse(token.expires_at);
  if (!Number.isFinite(createdMs) || !Number.isFinite(expiresMs)) return null;
  const diffSec = Math.round((expiresMs - createdMs) / 1000);
  return diffSec > 0 ? diffSec : null;
}

/** Returns a static token's normalized allowed operations, events, and transports across both wire spellings. */
export function normalizeStaticTokenScope(token: {
  allow?: readonly string[];
  allowed_operations?: readonly string[];
  events?: readonly string[];
  allowed_events?: readonly string[];
  transports?: readonly string[];
  allowed_transports?: readonly string[];
}): {
  allow: readonly string[];
  events: readonly string[];
  transports: readonly string[];
} {
  // Support canonical ExecutionTokenResponse keys (allow/events/transports) and Grant-style aliases defensively.
  return {
    allow: token.allow ?? token.allowed_operations ?? [],
    events: token.events ?? token.allowed_events ?? [],
    transports: token.transports ?? token.allowed_transports ?? [],
  };
}

/** Generates the exact reproducible `fused-cli grant mint <grant> --static ...` command for a static token. */
export function generateStaticTokenMintCommand(
  grantName: string,
  token: StaticTokenCodegenInput
): string {
  const scope = normalizeStaticTokenScope(token);
  const parts = [
    `fused-cli grant mint ${shellSingleQuote(grantName)} --static`,
    `--name ${shellSingleQuote(token.name)}`,
  ];
  appendRepeatedFlags(parts, "--allow", scope.allow);
  appendRepeatedFlags(parts, "--event", scope.events);
  appendRepeatedFlags(parts, "--transport", scope.transports);
  const lifetimeSec = resolveStaticTokenLifetimeSec(token);
  // Preserve token lifetime narrowing when the source token had an expiry window.
  if (lifetimeSec) {
    parts.push(
      `--expires-in ${shellSingleQuote(formatGrantDuration(lifetimeSec))}`
    );
  }
  // Include narrowed execution rate and concurrency caps when present.
  if (token.rate_limit_rpm && token.rate_limit_rpm > 0) {
    parts.push(`--rate-limit-rpm ${token.rate_limit_rpm}`);
  }
  if (token.concurrency_limit && token.concurrency_limit > 0) {
    parts.push(`--concurrency-limit ${token.concurrency_limit}`);
  }
  // Include delegation opt-in when the static token was issued with delegation enabled.
  if (token.can_delegate) {
    parts.push("--can-delegate");
  }
  return parts.join(" ");
}

/** Classifies a static Execution Token as active, revoked, or expired against the current clock. */
export function resolveStaticTokenStatus(
  token: Pick<ExecutionTokenSummary, "revoked_at" | "expires_at">,
  nowMs: number = Date.now()
): "active" | "revoked" | "expired" {
  // Explicit revocation takes precedence over expiration for operational clarity.
  if (token.revoked_at) return "revoked";
  // Compare optional expires_at against current UTC time.
  if (token.expires_at) {
    const expMs = Date.parse(token.expires_at);
    if (Number.isFinite(expMs) && expMs <= nowMs) return "expired";
  }
  return "active";
}

/** Formats an OIDC ClaimRule into a concise human-readable predicate string for badges and tables. */
export function formatClaimRuleSummary(rule: OIDCClaimRule): string {
  const target =
    rule.claim !== undefined
      ? rule.claim
      : Array.isArray(rule.path)
        ? rule.path.join(".")
        : "(unknown)";
  // Render operator-specific operands cleanly without raw JSON clutter.
  if (rule.op === "exists") return `${target} exists`;
  if (rule.op === "in") {
    const list = (rule.values ?? []).map((v) => JSON.stringify(v)).join(", ");
    return `${target} in [${list}]`;
  }
  return `${target} ${rule.op} ${JSON.stringify(rule.value)}`;
}

/** Builds the exact Engine approval decision payload with strictly mutually-exclusive canonical UUID selectors. */
export function buildGateDecisionPayload(
  gate: Pick<
    GrantServiceApproval,
    "service_id" | "app_family_id" | "approving_team_id"
  >,
  reason: string,
  changeRequestId?: string
): GrantApprovalDecisionRequest {
  const payload: GrantApprovalDecisionRequest = {};
  // Engine enforces mutual exclusivity across service, app, and team selectors; send only the single canonical UUID.
  if (gate.service_id) {
    payload.service = gate.service_id;
  } else if (gate.app_family_id) {
    payload.app = gate.app_family_id;
  } else {
    payload.team = gate.approving_team_id;
  }
  // Scope decisions to a staged change request only when resolving a pending widening diff.
  if (changeRequestId) payload.change_request_id = changeRequestId;
  // Omit blank or whitespace-only reasons so Engine records a clean empty reason.
  if (reason.trim()) payload.reason = reason.trim();
  return payload;
}

/** Formats an ISO timestamp for compact display in Grant tables and approval logs. */
export function formatGrantTimestamp(iso?: string): string {
  // Show a calm em-dash when a timestamp has never occurred (e.g., never used or no expiry).
  if (!iso) return "—";
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return iso;
  return date.toLocaleString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
    hour: "2-digit",
    minute: "2-digit",
  });
}
