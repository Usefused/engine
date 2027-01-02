// Pure inline autocomplete, query planning, and snippet insertion helpers for Fused v1 `fused.call("<service>:<operation>", ...)`.

import {
  detectEndpointOperationSurface,
  formatSurfaceOperationCallId,
  isOperationSurface,
  stripOperationSurfaceSuffix,
  type OperationSurface,
} from "./mcp-catalog.ts";

export type FusedCallOperationSurface = OperationSurface;

export interface FusedCallSuggestion {
  /** Canonical call identifier `<serviceSlug>[/mcp|/a2a]:<operationName>`. */
  callId: string;
  /** Bare lowercase flat-catalog base service slug before any `/mcp` or `/a2a` surface suffix. */
  serviceSlug: string;
  /** Optional secondary surface namespace ("mcp" or "a2a"); empty string or omitted for primary contracts. */
  surface?: FusedCallOperationSurface;
  /** Human-readable service display name when available. */
  serviceName?: string;
  /** Optional provider-qualified reference (e.g. `@stripe/stripe`) for alias matching. */
  serviceRef?: string;
  /** Operation identifier after `:`. */
  operationName: string;
  /** Optional HTTP verb or surface badge (GET, POST, MCP, A2A, etc.). */
  method?: string;
  /** Optional HTTP route path (e.g. `/v1/refunds`). */
  path?: string;
  /** Optional short operation summary. */
  description?: string;
  /** Optional required parameter keys to scaffold inside `{ ... }` when available. */
  requiredParams?: string[];
  /** Marks operations already selected in the Config picker so they rank ahead of ties. */
  selected?: boolean;
  /** Marks deprecated endpoints so users see a visual hint and lower sort rank. */
  deprecated?: boolean;
}

export interface FusedCallContext {
  /** Prefix typed between the opening quote and the cursor. */
  query: string;
  /** Opening quote delimiter (`"` or `'`). */
  quote: '"' | "'";
  /** Offset immediately after the opening quote. */
  tokenStart: number;
  /** Offset of the closing quote when present on the same line, otherwise cursorIndex. */
  tokenEnd: number;
  /** True when a matching closing quote already exists at tokenEnd. */
  hasClosingQuote: boolean;
  /** True when triggered at `fused.call(|)` via Ctrl+Space before an opening quote is typed. */
  needsOpeningQuote?: boolean;
  /** True when a closing `)` immediately follows the call ID argument. */
  hasClosingParen: boolean;
  /** True when a comma and second argument already follow the call ID literal. */
  hasArgsObject: boolean;
}

export interface FusedCallQueryPlan {
  raw: string;
  hasColon: boolean;
  serviceFilter: string;
  operationQuery: string;
}

export interface FusedCallServiceTarget {
  serviceId: string;
  serviceSlug: string;
  serviceName: string;
  canonicalRef?: string;
  version: string;
}

export interface FusedCallSearchRequest {
  service: FusedCallServiceTarget;
  q: string;
}

export interface FusedCallSelection {
  start: number;
  end: number;
  direction: "none";
}

export interface FusedCallCompletionResult {
  nextValue: string;
  nextSelection: FusedCallSelection;
}

type CursorLexicalState =
  | { kind: "plain" }
  | { kind: "string"; quote: '"' | "'"; quoteStart: number }
  | { kind: "other" };

export const VALID_JS_IDENT = /^[A-Za-z_$][A-Za-z0-9_$]*$/;
const FUSED_CALL_PREFIX_PATTERN = /(?:^|[^A-Za-z0-9_$])fused\s*\.\s*call\s*(?:<[^;]*>\s*)?\(\s*$/;

const METHOD_BADGE_CLASSES: Record<string, string> = {
  GET: "bg-emerald-50 text-emerald-700",
  POST: "bg-blue-50 text-blue-700",
  PUT: "bg-amber-50 text-amber-700",
  PATCH: "bg-amber-50 text-amber-700",
  DELETE: "bg-red-50 text-red-700",
  MCP: "bg-indigo-50 text-indigo-700",
  A2A: "bg-purple-50 text-purple-700",
};

/** Formats `<slug>:<op>`, `<slug>/mcp:<op>`, or `<slug>/a2a:<action>` from one endpoint summary via shared surface rules. */
export function formatFusedCallId(
  serviceSlug: string,
  endpoint: Parameters<typeof detectEndpointOperationSurface>[0] & { name: string },
): { callId: string; surface: OperationSurface } {
  const surface = detectEndpointOperationSurface(endpoint);
  return { callId: formatSurfaceOperationCallId(serviceSlug, surface, endpoint.name), surface };
}

/** Extracts the effective surface ("mcp", "a2a", or "") carried by a FusedCallSuggestion. */
function suggestionSurface(item: FusedCallSuggestion): OperationSurface {
  // Prefer explicit surface metadata when populated.
  if (item.surface && isOperationSurface(item.surface)) return item.surface;
  const colonIndex = item.callId.indexOf(":");
  // Derive surface from the prefix before `:` when constructing suggestions from raw call IDs.
  return colonIndex > 0 ? stripOperationSurfaceSuffix(item.callId.slice(0, colonIndex)).surface : "";
}

/** Maps HTTP verb labels to compact semantic badge classes shared by inline completion and quick-insert lists. */
export function fusedCallMethodBadgeClass(method?: string): string {
  return METHOD_BADGE_CLASSES[(method ?? "").toUpperCase()] ?? "bg-slate-100 text-slate-600";
}

/** Checks whether pos starts a single-line (`//`) or block (`/*`) comment. */
export function isCommentStart(source: string, pos: number): boolean {
  return source[pos] === "/" && (source[pos + 1] === "/" || source[pos + 1] === "*");
}

/** Extracts the bare lowercase flat-catalog service slug (stripping optional `@publisher/` prefixes). */
export function canonicalCallServiceSlug(raw: string): string {
  const trimmed = raw.trim().toLowerCase();
  // Empty references remain empty so callers can fall back cleanly.
  if (!trimmed) return "";
  const slashIndex = trimmed.lastIndexOf("/");
  // Provider-qualified refs (`@stripe/stripe`) address the flat catalog via their trailing service slug.
  return slashIndex >= 0 ? trimmed.slice(slashIndex + 1) : trimmed;
}

/**
 * Assigns clean unambiguous bare call slugs (`stripe`) to `@provider/<bare>` targets when only one
 * enabled workspace service maps to `<bare>`, while preserving full scoped refs (`@acme/billing`,
 * `@partner/billing`) whenever two or more enabled services collide on the same bare slug.
 */
export function assignCanonicalCallServiceSlugs(targets: FusedCallServiceTarget[]): FusedCallServiceTarget[] {
  const bareCounts = new Map<string, number>();
  for (const target of targets) {
    const rawRef = (target.canonicalRef || target.serviceSlug || "").trim().toLowerCase();
    const bare = canonicalCallServiceSlug(rawRef);
    // Count every enabled target sharing each bare slug so ambiguous pairs stay provider-scoped.
    if (bare) bareCounts.set(bare, (bareCounts.get(bare) ?? 0) + 1);
  }
  return targets.map((target) => {
    const rawRef = (target.canonicalRef || target.serviceSlug || "").trim().toLowerCase();
    const bare = canonicalCallServiceSlug(rawRef);
    // Shorten `@provider/<bare>` strictly when `<bare>` is non-empty and unique across enabled services.
    const resolvedSlug =
      rawRef.startsWith("@") && bare
        ? bareCounts.get(bare) === 1
          ? bare
          : rawRef
        : bare || rawRef;
    // Retain provider-qualified canonicalRef so both bare (`stripe:`) and scoped (`@local/stripe:`) queries match.
    const resolvedRef = target.canonicalRef?.trim() || (rawRef.startsWith("@") ? rawRef : undefined);
    return {
      ...target,
      serviceSlug: resolvedSlug,
      canonicalRef: resolvedRef,
    };
  });
}

/** Parses inline and quick-search queries into service-scoped (`stripe:`, `stripe:refund`) or bare fuzzy modes. */
export function parseFusedCallQuery(query: string): FusedCallQueryPlan {
  const colonIndex = query.indexOf(":");
  // Bare queries without `:` search across all enabled services by name, path, and description.
  if (colonIndex === -1) {
    return { raw: query, hasColon: false, serviceFilter: "", operationQuery: query.trim() };
  }
  return {
    raw: query,
    hasColon: true,
    serviceFilter: query.slice(0, colonIndex).trim().toLowerCase(),
    operationQuery: query.slice(colonIndex + 1).trim(),
  };
}

/** Checks whether any candidate identifier matches a predicate cleanly while skipping blank labels. */
function matchesAnyCandidate(candidates: string[], predicate: (candidate: string) => boolean): boolean {
  return candidates.some((candidate) => Boolean(candidate) && predicate(candidate));
}

/** Scores a provider-scoped filter (`@local/stripe`, `@acme/`) strictly against provider-qualified candidates. */
function scoreScopedServiceMatch(candidates: string[], filter: string): number {
  // Exact scoped match ranks highest and prevents cross-provider collisions.
  if (matchesAnyCandidate(candidates, (value) => value === filter)) return 100;
  // Prefix match on scoped ref supports incremental typing like `@local/str`.
  if (matchesAnyCandidate(candidates, (value) => value.startsWith(filter))) return 60;
  // Substring fallback on scoped ref keeps partial provider/slug typing helpful.
  if (matchesAnyCandidate(candidates, (value) => value.includes(filter))) return 20;
  return 0;
}

/** Scores a bare (unscoped) service filter against slug, canonical ref, bare suffix, and display name. */
function scoreBareServiceMatch(slugCandidates: string[], name: string, filter: string): number {
  // Exact slug, canonical-ref, or bare-slug matches win unconditionally over broader prefix/substring hits.
  if (matchesAnyCandidate(slugCandidates, (value) => value === filter)) return 100;
  // Prefix matches on slug, canonical ref, or bare slug rank ahead of display-name and substring matches.
  if (matchesAnyCandidate(slugCandidates, (value) => value.startsWith(filter))) return 60;
  // Exact human display-name matches rank ahead of display-name prefix matches.
  if (name === filter) return 55;
  // Display-name prefix matches rank ahead of substring matches.
  if (name.startsWith(filter)) return 40;
  // Substring fallback across slug, ref, bare slug, and display name catches partial words.
  if (matchesAnyCandidate([...slugCandidates, name], (value) => value.includes(filter))) return 20;
  return 0;
}

/** Scores how closely one service target matches a lowercase service filter token (higher is better, 0 = no match). */
export function scoreServiceMatch(
  target: { serviceSlug: string; serviceName?: string; canonicalRef?: string },
  filter: string,
): number {
  // Blank filters match every service equally when browsing.
  if (!filter) return 1;
  const slug = target.serviceSlug.toLowerCase();
  const ref = (target.canonicalRef ?? "").toLowerCase();
  // Scoped filters (`@local/stripe`, `@acme/`) must match provider-qualified refs strictly without stripping scope.
  if (filter.startsWith("@") || filter.includes("/")) {
    return scoreScopedServiceMatch([slug, ref], filter);
  }
  const bareSlug = canonicalCallServiceSlug(ref || slug);
  const name = (target.serviceName ?? "").toLowerCase();
  return scoreBareServiceMatch([slug, ref, bareSlug], name, filter);
}

/** Plans service-scoped `searchEndpoints` requests for `<service>[/mcp|/a2a]:` and `<service>[/mcp|/a2a]:<op>` queries. */
function planColonScopedRequests(
  services: FusedCallServiceTarget[],
  plan: FusedCallQueryPlan,
  maxServices: number,
): FusedCallSearchRequest[] {
  // Match services on the base service filter after stripping any optional `/mcp` or `/a2a` surface suffix.
  const { baseTarget: baseFilter } = stripOperationSurfaceSuffix(plan.serviceFilter);
  const scored = services
    .map((service) => ({ service, score: scoreServiceMatch(service, baseFilter) }))
    .filter((entry) => entry.score > 0)
    .sort((left, right) => right.score - left.score || left.service.serviceSlug.localeCompare(right.service.serviceSlug));
  // Prefer exact slug matches (e.g. `stripe`) so sibling services like `stripe-legacy` do not add noise.
  const exactOnly = scored.filter((entry) => entry.score === 100);
  const chosen = (exactOnly.length > 0 ? exactOnly : scored).slice(0, maxServices);
  return chosen.map((entry) => ({ service: entry.service, q: plan.operationQuery }));
}

/** Plans single-token bare queries so service-prefix matches list operations while remaining services search by term. */
function planSingleTokenBareRequests(
  services: FusedCallServiceTarget[],
  operationQuery: string,
  maxServices: number,
): FusedCallSearchRequest[] {
  const lowerQuery = operationQuery.toLowerCase();
  const matching: FusedCallServiceTarget[] = [];
  const others: FusedCallServiceTarget[] = [];
  for (const service of services) {
    // Prefix-matching services browse with `q: ""` so typing `str` surfaces `stripe:*` operations immediately.
    if (scoreServiceMatch(service, lowerQuery) >= 60) matching.push(service);
    else others.push(service);
  }
  const requests = matching.slice(0, maxServices).map((service) => ({ service, q: "" }));
  const remaining = maxServices - requests.length;
  // Fill remaining request budget by searching non-matching services with the typed term.
  if (remaining > 0) {
    requests.push(...others.slice(0, remaining).map((service) => ({ service, q: operationQuery })));
  }
  return requests;
}

/** Plans bounded per-service `searchEndpoints` requests for `stripe:`, `stripe:refund`, and bare fuzzy queries. */
export function planFusedCallSearchRequests(
  services: FusedCallServiceTarget[],
  query: string,
  maxServices = 6,
): FusedCallSearchRequest[] {
  // Skip network planning when no workspace services are enabled or cap is non-positive.
  if (services.length === 0 || maxServices <= 0) return [];
  const plan = parseFusedCallQuery(query);
  // Service-scoped queries (`stripe:` or `stripe:refund`) restrict requests strictly to matching services.
  if (plan.hasColon) return planColonScopedRequests(services, plan, maxServices);
  // Blank queries browse a bounded slice of enabled services using empty `q` (`name ASC` on Registry).
  if (!plan.operationQuery) return services.slice(0, maxServices).map((service) => ({ service, q: "" }));
  // Single-token bare prefixes check service slugs first; multi-word fuzzy text searches across enabled services.
  if (!/\s/.test(plan.operationQuery)) return planSingleTokenBareRequests(services, plan.operationQuery, maxServices);
  return services.slice(0, maxServices).map((service) => ({ service, q: plan.operationQuery }));
}

/** Advances past a line or block comment up to limit, reporting whether limit fell inside the comment. */
export function advanceComment(source: string, pos: number, limit: number): { next: number; inside: boolean } {
  // Line comments terminate at the first newline or limit.
  if (source[pos + 1] === "/") {
    let end = pos + 2;
    while (end < limit && source[end] !== "\n" && source[end] !== "\r") end++;
    return { next: end, inside: end >= limit };
  }
  const close = source.indexOf("*/", pos + 2);
  // Missing or past-limit closing markers mean cursor sits inside the block comment.
  if (close === -1 || close + 2 > limit) return { next: limit, inside: true };
  return { next: close + 2, inside: false };
}

/** Advances through a single- or double-quoted string up to limit, reporting whether the string stayed open at limit. */
export function advanceQuotedString(source: string, pos: number, limit: number): { next: number; open: boolean } {
  const quote = source[pos];
  let end = pos + 1;
  while (end < limit) {
    const ch = source[end];
    if (ch === "\\") {
      end += 2;
      continue;
    }
    // Raw newlines end malformed single-line strings rather than leaking across subsequent lines.
    if (ch === "\n" || ch === "\r" || ch === quote) return { next: end + 1, open: false };
    end++;
  }
  return { next: limit, open: true };
}

/** Advances through static template literal text up to closing backtick, `${`, or limit. */
export function advanceTemplateChunk(
  source: string,
  pos: number,
  limit: number,
): { next: number; kind: "closed" | "expr" | "inside" } {
  let end = pos;
  while (end < limit) {
    const ch = source[end];
    if (ch === "\\") {
      end += 2;
      continue;
    }
    if (ch === "`") return { next: end + 1, kind: "closed" };
    if (ch === "$" && source[end + 1] === "{") return { next: end + 2, kind: "expr" };
    end++;
  }
  return { next: limit, kind: "inside" };
}

/** Advances one template literal starting after its opening backtick, updating brace depth stack. */
function stepTemplateStart(
  source: string,
  pos: number,
  cursorIndex: number,
  templateBraceDepths: number[],
): number | CursorLexicalState {
  const result = advanceTemplateChunk(source, pos + 1, cursorIndex);
  if (result.kind === "inside") return { kind: "other" };
  if (result.kind === "expr") templateBraceDepths.push(0);
  return result.next;
}

/** Advances one lexical token at pos up to cursorIndex, returning next offset or a terminal cursor state. */
function stepLexicalCursor(
  source: string,
  pos: number,
  cursorIndex: number,
  templateBraceDepths: number[],
): number | CursorLexicalState {
  const ch = source[pos];
  // Comments suppress autocomplete completely when covering cursorIndex.
  if (isCommentStart(source, pos)) {
    const result = advanceComment(source, pos, cursorIndex);
    return result.inside ? { kind: "other" } : result.next;
  }
  // Single- or double-quoted strings return active string coordinates when still open at cursorIndex.
  if (ch === '"' || ch === "'") {
    const result = advanceQuotedString(source, pos, cursorIndex);
    return result.open ? { kind: "string", quote: ch, quoteStart: pos } : result.next;
  }
  // Template literals suppress static text while resuming code scanning inside `${...}` expressions.
  if (ch === "`") return stepTemplateStart(source, pos, cursorIndex, templateBraceDepths);
  const next = advanceTemplateBraceOrChar(source, pos, cursorIndex, templateBraceDepths);
  return next < 0 ? { kind: "other" } : next;
}

/** Classifies whether cursorIndex sits in plain code, an active single/double string, or non-triggering trivia. */
function classifyCursorLexicalState(source: string, cursorIndex: number): CursorLexicalState {
  let pos = 0;
  const templateBraceDepths: number[] = [];
  while (pos < cursorIndex) {
    const step = stepLexicalCursor(source, pos, cursorIndex, templateBraceDepths);
    if (typeof step !== "number") return step;
    pos = step;
  }
  return { kind: "plain" };
}

/** Advances one code character while tracking nested braces inside active `${...}` template interpolations. */
function advanceTemplateBraceOrChar(
  source: string,
  pos: number,
  cursorIndex: number,
  templateBraceDepths: number[],
): number {
  const ch = source[pos];
  // Outside template expressions every code character advances by one.
  if (templateBraceDepths.length === 0) return pos + 1;
  if (ch === "{") {
    templateBraceDepths[templateBraceDepths.length - 1]++;
    return pos + 1;
  }
  if (ch !== "}") return pos + 1;
  if (templateBraceDepths[templateBraceDepths.length - 1] > 0) {
    templateBraceDepths[templateBraceDepths.length - 1]--;
    return pos + 1;
  }
  templateBraceDepths.pop();
  const resumed = advanceTemplateChunk(source, pos + 1, cursorIndex);
  if (resumed.kind === "inside") return -1;
  if (resumed.kind === "expr") templateBraceDepths.push(0);
  return resumed.next;
}

/** Strips comments from a prefix slice while preserving string literals so `"//"` stays intact. */
export function stripCommentsKeepingOffsets(prefix: string): string {
  const chunks: string[] = [];
  let pos = 0;
  while (pos < prefix.length) {
    const ch = prefix[pos];
    // Replace comments with spaces while keeping line breaks aligned.
    if (isCommentStart(prefix, pos)) {
      const result = advanceComment(prefix, pos, prefix.length);
      chunks.push(prefix.slice(pos, result.next).replace(/[^\r\n]/g, " "));
      pos = result.next;
      continue;
    }
    // Preserve earlier string literals verbatim so comment-like characters inside them are ignored.
    if (ch === '"' || ch === "'") {
      const result = advanceQuotedString(prefix, pos, prefix.length);
      chunks.push(prefix.slice(pos, result.next));
      pos = result.next;
      continue;
    }
    chunks.push(ch);
    pos++;
  }
  return chunks.join("");
}

/** Skips forward past whitespace and comments to inspect the next structural token after a string literal. */
export function skipForwardTrivia(source: string, start: number): number {
  let pos = start;
  while (pos < source.length) {
    const ch = source[pos];
    if (/\s/.test(ch)) {
      pos++;
      continue;
    }
    if (isCommentStart(source, pos)) {
      const result = advanceComment(source, pos, source.length);
      pos = result.next;
      continue;
    }
    break;
  }
  return pos;
}

/** Scans forward on the current line to locate an unescaped matching closing quote if present. */
function findClosingQuoteOnLine(
  source: string,
  cursorIndex: number,
  quote: '"' | "'",
): { tokenEnd: number; hasClosingQuote: boolean } {
  let scan = cursorIndex;
  while (scan < source.length) {
    const ch = source[scan];
    if (ch === "\\") {
      scan += 2;
      continue;
    }
    if (ch === "\n" || ch === "\r") break;
    if (ch === quote) return { tokenEnd: scan, hasClosingQuote: true };
    scan++;
  }
  return { tokenEnd: cursorIndex, hasClosingQuote: false };
}

/** Builds an unquoted Ctrl+Space completion context when cursor sits immediately after `fused.call(`. */
function detectUnquotedCallContext(source: string, cursorIndex: number): FusedCallContext | null {
  const prefixCode = stripCommentsKeepingOffsets(source.slice(0, cursorIndex));
  // Only an immediate `fused.call(` prefix admits unquoted Ctrl+Space completion.
  if (!FUSED_CALL_PREFIX_PATTERN.test(prefixCode)) return null;
  const nextChar = source[skipForwardTrivia(source, cursorIndex)] ?? "";
  return {
    query: "",
    quote: '"',
    tokenStart: cursorIndex,
    tokenEnd: cursorIndex,
    hasClosingQuote: false,
    needsOpeningQuote: true,
    hasClosingParen: nextChar === ")",
    hasArgsObject: nextChar === ",",
  };
}

/** Detects whether the caret sits inside `fused.call("...` (or `fused.call(|)` when allowUnquoted is true). */
export function detectFusedCallContext(
  source: string,
  cursorIndex: number,
  allowUnquoted = false,
): FusedCallContext | null {
  // Reject out-of-range cursor indices fail-closed.
  if (cursorIndex < 0 || cursorIndex > source.length) return null;
  const lexical = classifyCursorLexicalState(source, cursorIndex);

  // Explicit Ctrl+Space right after `fused.call(` can open completions before an opening quote is typed.
  if (lexical.kind === "plain") {
    return allowUnquoted ? detectUnquotedCallContext(source, cursorIndex) : null;
  }
  // Comments and static template text never trigger call autocomplete.
  if (lexical.kind !== "string") return null;

  const prefixCode = stripCommentsKeepingOffsets(source.slice(0, lexical.quoteStart));
  // Require the string to be the first argument immediately following `fused.call(`.
  if (!FUSED_CALL_PREFIX_PATTERN.test(prefixCode)) return null;

  const tokenStart = lexical.quoteStart + 1;
  const { tokenEnd, hasClosingQuote } = findClosingQuoteOnLine(source, cursorIndex, lexical.quote);
  const nextChar = source[skipForwardTrivia(source, hasClosingQuote ? tokenEnd + 1 : tokenEnd)] ?? "";

  return {
    query: source.slice(tokenStart, cursorIndex),
    quote: lexical.quote,
    tokenStart,
    tokenEnd,
    hasClosingQuote,
    hasClosingParen: nextChar === ")",
    hasArgsObject: nextChar === ",",
  };
}

/** Checks whether needle characters appear in order inside haystack for lightweight fuzzy matching. */
export function isFuzzySubsequence(haystack: string, needle: string): boolean {
  let needleIndex = 0;
  for (let index = 0; index < haystack.length && needleIndex < needle.length; index++) {
    if (haystack[index] === needle[needleIndex]) needleIndex++;
  }
  return needleIndex === needle.length;
}

/** Collects lowercase canonical callId plus optional provider-qualified `<serviceRef>[/mcp|/a2a]:<op>` alias. */
function suggestionCallIdCandidates(item: FusedCallSuggestion): string[] {
  const callId = item.callId.toLowerCase();
  const ref = item.serviceRef?.toLowerCase() ?? "";
  const surf = suggestionSurface(item);
  // Preserve secondary `/mcp` or `/a2a` surface on provider-qualified aliases so scoped queries rank accurately.
  if (!ref) return [callId];
  const refTarget = surf ? `${ref}/${surf}` : ref;
  return [callId, `${refTarget}:${item.operationName.toLowerCase()}`];
}

/** Collects lowercase service identifier candidates (call slug, provider ref, and bare suffix) for term matching. */
function suggestionServiceCandidates(item: FusedCallSuggestion): string[] {
  const slug = item.serviceSlug.toLowerCase();
  const ref = item.serviceRef?.toLowerCase() ?? "";
  const bareSlug = canonicalCallServiceSlug(ref || slug);
  return [slug, ref, bareSlug];
}

/** Scores one normalized search term against operation identifiers, paths, and descriptions (0 = no match). */
function scoreTermMatch(item: FusedCallSuggestion, term: string): number {
  const callIds = suggestionCallIdCandidates(item);
  const serviceIds = suggestionServiceCandidates(item);
  const op = item.operationName.toLowerCase();
  const pathText = item.path?.toLowerCase() ?? "";
  const descText = item.description?.toLowerCase() ?? "";
  const nameText = item.serviceName?.toLowerCase() ?? "";
  const rankedChecks: Array<[boolean, number]> = [
    [matchesAnyCandidate(callIds, (value) => value === term), 140],
    [op === term, 120],
    [matchesAnyCandidate(callIds, (value) => value.startsWith(term)), 105],
    [op.startsWith(term), 95],
    [matchesAnyCandidate(serviceIds, (value) => value === term), 85],
    [matchesAnyCandidate(serviceIds, (value) => value.startsWith(term)), 75],
    [op.includes(term), 60],
    [matchesAnyCandidate(callIds, (value) => value.includes(term)), 55],
    [pathText.includes(term), 45],
    [descText.includes(term), 35],
    [nameText.includes(term), 30],
    [term.length >= 2 && matchesAnyCandidate([op, ...callIds], (value) => isFuzzySubsequence(value, term)), 15],
  ];
  const hit = rankedChecks.find(([matched]) => matched);
  return hit ? hit[1] : 0;
}

/** Scores one post-colon operation term strictly against operation name, path, and description (never re-matching service slug chars). */
function scoreOperationTermMatch(item: FusedCallSuggestion, term: string): number {
  const op = item.operationName.toLowerCase();
  const pathText = item.path?.toLowerCase() ?? "";
  const descText = item.description?.toLowerCase() ?? "";
  const rankedChecks: Array<[boolean, number]> = [
    [op === term, 120],
    [op.startsWith(term), 95],
    [op.includes(term), 60],
    [pathText.includes(term), 45],
    [descText.includes(term), 35],
    [term.length >= 2 && isFuzzySubsequence(op, term), 15],
  ];
  const hit = rankedChecks.find(([matched]) => matched);
  return hit ? hit[1] : 0;
}

/** Sums scores across all whitespace-separated query terms, returning 0 if any term fails to match. */
function scoreAllTerms(
  item: FusedCallSuggestion,
  terms: string[],
  matcher: (candidate: FusedCallSuggestion, term: string) => number = scoreTermMatch,
): number {
  let total = 0;
  for (const term of terms) {
    const score = matcher(item, term);
    // Every entered keyword must match so multi-word queries like `refund invoice` stay precise.
    if (score === 0) return 0;
    total += score;
  }
  return total;
}

/** Merges two duplicate suggestions for the same callId while retaining richer metadata and selection flags. */
function mergeTwoSuggestions(existing: FusedCallSuggestion, incoming: FusedCallSuggestion): FusedCallSuggestion {
  return {
    ...existing,
    ...incoming,
    serviceName: incoming.serviceName || existing.serviceName,
    serviceRef: incoming.serviceRef || existing.serviceRef,
    method: incoming.method || existing.method,
    path: incoming.path || existing.path,
    description: incoming.description || existing.description,
    requiredParams: incoming.requiredParams?.length ? incoming.requiredParams : existing.requiredParams,
    selected: Boolean(existing.selected || incoming.selected),
    deprecated: incoming.deprecated ?? existing.deprecated,
  };
}

/** Deduplicates callId candidates across picker selections and server search pages. */
function mergeSuggestionCandidates(items: FusedCallSuggestion[]): FusedCallSuggestion[] {
  const byId = new Map<string, FusedCallSuggestion>();
  for (const item of items) {
    // Ignore malformed entries missing a canonical `<service>:<operation>` identifier.
    if (!item.callId) continue;
    const key = item.callId.toLowerCase();
    const existing = byId.get(key);
    byId.set(key, existing ? mergeTwoSuggestions(existing, item) : item);
  }
  return [...byId.values()];
}

/** Computes the exact/prefix callId boost against both canonical callId and provider-qualified alias. */
function scoreFullCallIdBoost(item: FusedCallSuggestion, fullLower: string): number {
  // Omit callId boosts when the user typed an empty query string.
  if (!fullLower) return 0;
  const callIds = suggestionCallIdCandidates(item);
  // Exact match against either canonical callId or provider-qualified alias receives top boost.
  if (matchesAnyCandidate(callIds, (value) => value === fullLower)) return 200;
  // Prefix match against either canonical callId or provider-qualified alias ranks ahead of non-prefix matches.
  if (matchesAnyCandidate(callIds, (value) => value.startsWith(fullLower))) return 120;
  return 0;
}

/** Scores one suggestion against a colon-scoped `<service>[/mcp|/a2a]:` or `<service>[/mcp|/a2a]:<op>` query (0 excludes it). */
function scoreColonScopedSuggestion(
  item: FusedCallSuggestion,
  serviceFilter: string,
  terms: string[],
  fullLower: string,
): number {
  const { baseTarget: baseFilter, surface } = stripOperationSurfaceSuffix(serviceFilter);
  const svcScore = scoreServiceMatch(
    { serviceSlug: item.serviceSlug, serviceName: item.serviceName, canonicalRef: item.serviceRef },
    baseFilter,
  );
  // Exclude items belonging to non-matching services whenever a service prefix was specified.
  if (svcScore === 0) return 0;
  // Isolate strictly to the requested `/mcp` or `/a2a` surface when explicitly qualified before `:`.
  if (surface && suggestionSurface(item) !== surface) return 0;
  let score = svcScore;
  // Require all operation terms after `:` to match the operation name, path, or description (not the already-matched service slug).
  if (terms.length > 0) {
    const termScore = scoreAllTerms(item, terms, scoreOperationTermMatch);
    // Drop non-matching operations within the scoped service.
    if (termScore === 0) return 0;
    score += termScore;
  }
  return score + scoreFullCallIdBoost(item, fullLower);
}

/** Computes a single suggestion's relevance score for the parsed query plan (0 excludes the item). */
function scoreSuggestionForPlan(
  item: FusedCallSuggestion,
  plan: FusedCallQueryPlan,
  terms: string[],
  fullLower: string,
): number {
  let score = 10;
  // Service-scoped queries (`stripe:` or `stripe:refund`) require a matching service first.
  if (plan.hasColon) {
    score = scoreColonScopedSuggestion(item, plan.serviceFilter, terms, fullLower);
  } else if (terms.length > 0) {
    score = scoreAllTerms(item, terms);
    if (score > 0 && item.callId.toLowerCase() === fullLower) score += 150;
  }
  if (score === 0) return 0;
  // Boost operations selected in Config and lightly demote deprecated endpoints.
  return score + (item.selected ? 25 : 0) - (item.deprecated ? 20 : 0);
}

/** Orders scored suggestions deterministically by relevance, picker selection, length, and lexical callId. */
function compareScoredSuggestions(
  left: { item: FusedCallSuggestion; score: number },
  right: { item: FusedCallSuggestion; score: number },
): number {
  if (right.score !== left.score) return right.score - left.score;
  if (Boolean(right.item.selected) !== Boolean(left.item.selected)) return right.item.selected ? 1 : -1;
  if (left.item.callId.length !== right.item.callId.length) return left.item.callId.length - right.item.callId.length;
  return left.item.callId.localeCompare(right.item.callId);
}

/** Ranks and filters workspace `service:operation` candidates for `stripe:`, `stripe:refund`, and bare fuzzy text. */
export function filterFusedCallSuggestions(
  items: FusedCallSuggestion[],
  query: string,
  limit = 12,
): FusedCallSuggestion[] {
  // Enforce a non-negative cap so callers can safely pass any limit.
  if (limit <= 0) return [];
  const plan = parseFusedCallQuery(query);
  const fullLower = query.trim().toLowerCase();
  const terms = plan.operationQuery ? plan.operationQuery.toLowerCase().split(/\s+/).filter(Boolean) : [];

  const scored = mergeSuggestionCandidates(items)
    .map((item) => ({ item, score: scoreSuggestionForPlan(item, plan, terms, fullLower) }))
    .filter((entry) => entry.score > 0)
    .sort(compareScoredSuggestions);
  return scored.slice(0, limit).map((entry) => entry.item);
}

/** Formats the parameter object stub and returns relative selection offsets inside `{ ... }`. */
function buildArgsObjectTemplate(requiredParams?: string[]): {
  text: string;
  selectionStartOffset: number;
  selectionEndOffset: number;
} {
  const cleanKeys = (requiredParams ?? []).map((key) => key.trim()).filter(Boolean);
  // Default to a highlighted placeholder comment when no required parameter names are known.
  if (cleanKeys.length === 0) {
    const text = "{ /* params */ }";
    const start = text.indexOf("/* params */");
    return { text, selectionStartOffset: start, selectionEndOffset: start + "/* params */".length };
  }
  const fields = cleanKeys.map((key) => `${VALID_JS_IDENT.test(key) ? key : JSON.stringify(key)}: ""`);
  const text = `{ ${fields.join(", ")} }`;
  // Land selection on the first parameter's empty literal value so typing fills it immediately.
  const firstValueIndex = text.indexOf('""');
  return {
    text,
    selectionStartOffset: firstValueIndex,
    selectionEndOffset: firstValueIndex + 2,
  };
}

/** Replaces the typed prefix in `fused.call("...` with `<service>:<operation>` and scaffolds params when absent. */
export function applyFusedCallCompletion(
  source: string,
  context: FusedCallContext,
  item: FusedCallSuggestion,
): FusedCallCompletionResult {
  const openQuote = context.needsOpeningQuote ? context.quote : "";
  // When a second argument already exists, replace only the call ID inside quotes so authored params stay intact.
  if (context.hasArgsObject) {
    const inserted = context.hasClosingQuote
      ? `${openQuote}${item.callId}`
      : `${openQuote}${item.callId}${context.quote}`;
    const nextValue = source.slice(0, context.tokenStart) + inserted + source.slice(context.tokenEnd);
    const caret = context.tokenStart + openQuote.length + item.callId.length + 1;
    return {
      nextValue,
      nextSelection: { start: caret, end: caret, direction: "none" },
    };
  }

  const args = buildArgsObjectTemplate(item.requiredParams);
  const replaceEnd = context.hasClosingQuote ? context.tokenEnd + 1 : context.tokenEnd;
  // Reuse an already-present closing `)` instead of appending a duplicate parenthesis.
  const closingParen = context.hasClosingParen ? "" : ")";
  const prefix = `${openQuote}${item.callId}${context.quote}, `;
  const replacement = `${prefix}${args.text}${closingParen}`;
  const nextValue = source.slice(0, context.tokenStart) + replacement + source.slice(replaceEnd);
  const argsBase = context.tokenStart + prefix.length;

  return {
    nextValue,
    nextSelection: {
      start: argsBase + args.selectionStartOffset,
      end: argsBase + args.selectionEndOffset,
      direction: "none",
    },
  };
}

/** Inserts `await fused.call("<service>:<operation>", { ... });` cleanly at the caret using current indentation. */
export function insertFusedCallSnippetAtCursor(
  source: string,
  cursorStart: number,
  cursorEnd: number,
  item: FusedCallSuggestion,
): FusedCallCompletionResult {
  const start = Math.max(0, Math.min(cursorStart, source.length));
  const end = Math.max(start, Math.min(cursorEnd, source.length));
  const args = buildArgsObjectTemplate(item.requiredParams);
  const callPrefix = `await fused.call(${JSON.stringify(item.callId)}, `;
  const callExpression = `${callPrefix}${args.text})`;

  const lineStart = source.lastIndexOf("\n", start - 1) + 1;
  const linePrefix = source.slice(lineStart, start);
  const indent = linePrefix.match(/^[ \t]*/)?.[0] ?? "";
  const trimmedPrefix = linePrefix.trimEnd();

  // Detect expression positions (e.g. `const res = |` or `return |`) where inserting inline without `;` fits cleanly.
  const isExpressionPosition =
    trimmedPrefix.length > 0 &&
    /(?:=|return|\(|,|:|\?|\|\||&&|\?\?)$/.test(trimmedPrefix) &&
    !trimmedPrefix.endsWith("=>");

  let inserted: string;
  let expressionOffset: number;
  if (isExpressionPosition) {
    // Add one separating space only when the preceding token lacks trailing whitespace.
    const pad = linePrefix.length === trimmedPrefix.length && !trimmedPrefix.endsWith("(") ? " " : "";
    inserted = `${pad}${callExpression}`;
    expressionOffset = pad.length;
  } else if (trimmedPrefix.length === 0) {
    // Caret sits on an empty or indentation-only line; emit a complete statement keeping the line's indentation.
    inserted = `${callExpression};`;
    expressionOffset = 0;
  } else {
    // Caret sits after an existing statement on the line; drop the new call cleanly onto the next indented line.
    const leading = `\n${indent}`;
    inserted = `${leading}${callExpression};`;
    expressionOffset = leading.length;
  }

  const nextValue = source.slice(0, start) + inserted + source.slice(end);
  const argsBase = start + expressionOffset + callPrefix.length;
  return {
    nextValue,
    nextSelection: {
      start: argsBase + args.selectionStartOffset,
      end: argsBase + args.selectionEndOffset,
      direction: "none",
    },
  };
}
