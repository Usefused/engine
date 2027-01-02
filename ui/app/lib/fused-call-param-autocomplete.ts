// Pure inline autocomplete detection, filtering, and insertion helpers for `fused.call("<service>:<operation>", { ... })` parameters.

import {
  VALID_JS_IDENT,
  advanceComment,
  advanceQuotedString,
  advanceTemplateChunk,
  isCommentStart,
  isFuzzySubsequence,
  skipForwardTrivia,
  stripCommentsKeepingOffsets,
  type FusedCallCompletionResult,
} from "./fused-call-autocomplete.ts";

export type FusedCallParamValueKind = "string" | "number" | "boolean" | "array" | "object" | "unknown";
export type FusedCallParamLocation = "path" | "query" | "header" | "cookie" | "body";

export interface FusedCallParamSuggestion {
  /** Exact flat input key expected inside `fused.call("<service>:<operation>", { ... })`. */
  name: string;
  /** Concise human-readable TypeScript-like type hint (e.g. `string`, `number`, `"company" | "individual"`). */
  type: string;
  /** Normalized value category used to scaffold an appropriate placeholder literal on insertion. */
  valueKind: FusedCallParamValueKind;
  /** True when the operation requires this parameter or body property. */
  required: boolean;
  /** Origin of the parameter in the underlying provider contract. */
  location: FusedCallParamLocation;
  /** Optional short description from OpenAPI/provider metadata. */
  description?: string;
}

export interface FusedCallParamsContext {
  /** Exact `<service>:<operation>` literal from the first argument of `fused.call(...)`. */
  callId: string;
  /** Partial property key typed immediately before the caret. */
  query: string;
  /** Offset of the opening `{` of the second argument object literal. */
  objectOpenPos: number;
  /** Start offset of the partial property key being completed. */
  tokenStart: number;
  /** End offset of the property key word at the caret. */
  tokenEnd: number;
  /** True when `:` immediately follows tokenEnd (author is renaming an existing key). */
  hasColonAfter: boolean;
  /** True when another property follows without an intervening `,` or `}` so insertion should append `,`. */
  needsTrailingComma: boolean;
  /** Top-level property keys already present in this params object literal (excluding tokenStart). */
  usedKeys: string[];
}

interface DelimiterFrame {
  kind: "{" | "(" | "[" | "${";
  pos: number;
}

const PARAM_KEY_CHAR = /[A-Za-z0-9_$-]/;
const FUSED_CALL_SECOND_ARG_PATTERN = /(?:^|[^A-Za-z0-9_$])fused\s*\.\s*call\s*(?:<[^;]*>\s*)?\(\s*(["'])([^"'\r\n]+)\1\s*,\s*$/;
const OPENING_DELIMITERS = new Set<DelimiterFrame["kind"]>(["{", "(", "["]);
const PROPERTY_END_DELIMITERS = new Set([":", ",", "}"]);
const TRAILING_NO_COMMA_CHARS = new Set(["", ",", "}"]);
const VALUE_PLACEHOLDERS: Record<FusedCallParamValueKind, string> = {
  number: "0",
  boolean: "false",
  array: "[]",
  object: "{}",
  string: '""',
  unknown: '""',
};

const CLOSING_TO_OPENING: Record<string, DelimiterFrame["kind"]> = { "}": "{", ")": "(", "]": "[" };

/** Advances past a template literal chunk at pos, pushing `${` onto stack or returning null if cursor is inside static text. */
function advanceTemplateIntoStack(source: string, pos: number, limit: number, stack: DelimiterFrame[]): number | null {
  const tpl = advanceTemplateChunk(source, pos, limit);
  if (tpl.kind === "inside") return null;
  if (tpl.kind === "expr") stack.push({ kind: "${", pos: tpl.next - 2 });
  return tpl.next;
}

/** Updates the active delimiter stack for a closing delimiter, resuming template scanning when closing `${`. */
function handleClosingDelimiter(
  source: string,
  pos: number,
  ch: string,
  limit: number,
  stack: DelimiterFrame[],
): number | null {
  const top = stack[stack.length - 1];
  // Closing `}` inside a template interpolation resumes scanning the surrounding template literal.
  if (ch === "}" && top?.kind === "${") {
    stack.pop();
    return advanceTemplateIntoStack(source, pos + 1, limit, stack);
  }
  // Pop matching delimiters while ignoring stray unmatched closers in incomplete edits.
  if (top && top.kind === CLOSING_TO_OPENING[ch]) stack.pop();
  return pos + 1;
}

/** Advances one lexical token while updating the delimiter stack; returns null if limit falls inside trivia/string/template. */
function stepDelimiterScan(source: string, pos: number, limit: number, stack: DelimiterFrame[]): number | null {
  const ch = source[pos];
  // Comments suppress parameter autocomplete when covering the caret.
  if (isCommentStart(source, pos)) {
    const comment = advanceComment(source, pos, limit);
    return comment.inside ? null : comment.next;
  }
  // Quoted strings suppress key completion while the caret sits inside a string literal.
  if (ch === '"' || ch === "'") {
    const str = advanceQuotedString(source, pos, limit);
    return str.open ? null : str.next;
  }
  // Template literals suppress static chunks and push a `${` frame for embedded expressions.
  if (ch === "`") return advanceTemplateIntoStack(source, pos + 1, limit, stack);
  // Push opening structural delimiters onto the nesting stack.
  if (OPENING_DELIMITERS.has(ch as DelimiterFrame["kind"])) {
    stack.push({ kind: ch as DelimiterFrame["kind"], pos });
    return pos + 1;
  }
  // Pop matching structural delimiters or resume template scanning on `}`.
  return ch in CLOSING_TO_OPENING ? handleClosingDelimiter(source, pos, ch, limit, stack) : pos + 1;
}

/** Scans code up to limit, returning the active delimiter stack or null when limit sits inside trivia/string/template. */
function scanDelimitersToCursor(source: string, limit: number): DelimiterFrame[] | null {
  // Reject out-of-range cursor indices fail-closed.
  if (limit < 0 || limit > source.length) return null;
  const stack: DelimiterFrame[] = [];
  let pos = 0;
  while (pos < limit) {
    const next = stepDelimiterScan(source, pos, limit, stack);
    // Abort scanning immediately once the caret is known to lie inside non-code trivia.
    if (next === null) return null;
    pos = next;
  }
  return stack;
}

/** Reads one top-level object property key starting at pos, returning key name and offset immediately after the key. */
function readObjectPropertyKey(source: string, pos: number): { name: string; end: number } | null {
  const ch = source[pos];
  // Quoted keys (`"foo-bar": ...`) slice inside the quotes for duplicate detection.
  if (ch === '"' || ch === "'") {
    const str = advanceQuotedString(source, pos, source.length);
    return str.open ? null : { name: source.slice(pos + 1, str.next - 1), end: str.next };
  }
  // Bare identifier keys start with a valid JS identifier character.
  if (!/[A-Za-z_$]/.test(ch)) return null;
  let end = pos + 1;
  while (end < source.length && PARAM_KEY_CHAR.test(source[end])) end++;
  return { name: source.slice(pos, end), end };
}

/** Advances past a comment or string literal inside a property value, returning null for ordinary code characters. */
function skipValueTriviaOrString(source: string, pos: number): number | null {
  if (isCommentStart(source, pos)) return advanceComment(source, pos, source.length).next;
  const ch = source[pos];
  if (ch === '"' || ch === "'") return advanceQuotedString(source, pos, source.length).next;
  return null;
}

/** Skips forward through one top-level property value up to the next depth-0 `,` or closing `}` of the params object. */
function skipPropertyValue(source: string, start: number): number {
  let pos = start;
  let depth = 0;
  while (pos < source.length) {
    const skipped = skipValueTriviaOrString(source, pos);
    if (skipped !== null) { pos = skipped; continue; }
    const ch = source[pos];
    // Closing delimiter at depth 0 ends the surrounding params object literal.
    if (ch in CLOSING_TO_OPENING) {
      if (depth === 0) return pos;
      depth--;
    } else if (ch === "{" || ch === "(" || ch === "[") {
      depth++;
    } else if (ch === "," && depth === 0) {
      // Top-level comma ends the current property value and advances to the next property.
      return pos + 1;
    }
    pos++;
  }
  return pos;
}

/** Collects top-level property keys already authored inside the params object literal, excluding activeTokenStart. */
function collectUsedObjectKeys(source: string, objectOpenPos: number, activeTokenStart: number): string[] {
  const keys = new Set<string>();
  let pos = objectOpenPos + 1;
  while (pos < source.length) {
    pos = skipForwardTrivia(source, pos);
    // Stop scanning once we reach the closing brace or end of buffer.
    if (pos >= source.length || source[pos] === "}") break;
    if (source[pos] === ",") { pos++; continue; }
    const keyStart = pos;
    const key = readObjectPropertyKey(source, pos);
    // Advance past spread syntax (`...rest`) or malformed expressions until the next top-level separator.
    if (!key) { pos = skipPropertyValue(source, pos); continue; }
    const afterKey = skipForwardTrivia(source, key.end);
    const nextChar = source[afterKey] ?? "";
    // Record completed keys (`key: val` or shorthand `key,`/`key}`), excluding the token under edit.
    if (keyStart !== activeTokenStart && PROPERTY_END_DELIMITERS.has(nextChar)) keys.add(key.name);
    pos = skipPropertyValue(source, nextChar === ":" ? afterKey + 1 : afterKey);
  }
  return [...keys];
}

/** Resolves the `<service>:<operation>` callId when the opening `{` at objectOpenPos is the 2nd arg of `fused.call(...)`. */
function matchFusedCallParamsHeader(source: string, objectOpenPos: number): string | null {
  const beforeBrace = stripCommentsKeepingOffsets(source.slice(0, objectOpenPos));
  const callMatch = FUSED_CALL_SECOND_ARG_PATTERN.exec(beforeBrace);
  // Only the second argument object literal of `fused.call("<service>:<op>", { ... })` triggers param completion.
  if (!callMatch) return null;
  const callId = callMatch[2].trim();
  return callId.includes(":") ? callId : null;
}

/** Verifies the caret sits at a top-level property key slot and returns the partial key bounds. */
function resolveKeySlotBounds(
  source: string,
  objectOpenPos: number,
  cursorIndex: number,
): { query: string; tokenStart: number; tokenEnd: number } | null {
  const query = /[A-Za-z0-9_$-]*$/.exec(source.slice(objectOpenPos + 1, cursorIndex))?.[0] ?? "";
  const tokenStart = cursorIndex - query.length;
  const beforeToken = stripCommentsKeepingOffsets(source.slice(objectOpenPos + 1, tokenStart)).trimEnd();
  // Key positions occur strictly right after `{` or after a top-level `,` (never after `:`, `.`, or a value).
  if (beforeToken.length > 0 && !beforeToken.endsWith(",")) return null;
  let tokenEnd = cursorIndex;
  while (tokenEnd < source.length && PARAM_KEY_CHAR.test(source[tokenEnd])) tokenEnd++;
  return { query, tokenStart, tokenEnd };
}

/** Detects whether the caret sits at a top-level property key inside `fused.call("<service>:<op>", { ... })`. */
export function detectFusedCallParamsContext(source: string, cursorIndex: number): FusedCallParamsContext | null {
  const stack = scanDelimitersToCursor(source, cursorIndex);
  const innermost = stack?.[stack.length - 1];
  // Require the caret to be in plain code directly inside an open `{` object literal.
  if (innermost?.kind !== "{") return null;

  const callId = matchFusedCallParamsHeader(source, innermost.pos);
  const slot = callId ? resolveKeySlotBounds(source, innermost.pos, cursorIndex) : null;
  if (!callId || !slot) return null;

  const nextChar = source[skipForwardTrivia(source, slot.tokenEnd)] ?? "";
  const hasColonAfter = nextChar === ":";
  // Append a trailing comma only when inserting a new property directly ahead of another property.
  const needsTrailingComma = !hasColonAfter && !TRAILING_NO_COMMA_CHARS.has(nextChar);

  return {
    callId,
    query: slot.query,
    objectOpenPos: innermost.pos,
    tokenStart: slot.tokenStart,
    tokenEnd: slot.tokenEnd,
    hasColonAfter,
    needsTrailingComma,
    usedKeys: collectUsedObjectKeys(source, innermost.pos, slot.tokenStart),
  };
}

/** Scores one parameter name against a lowercase key prefix (0 excludes non-matching names). */
function scoreParamMatch(param: FusedCallParamSuggestion, query: string): number {
  const name = param.name.toLowerCase();
  // Empty queries surface every remaining parameter ranked by requiredness and location.
  if (!query) return 50;
  if (name === query) return 140;
  if (name.startsWith(query)) return 110;
  if (name.includes(query)) return 75;
  // Subsequence fallback handles abbreviations like `ahn` -> `account_holder_name` without noisy description hits.
  return query.length >= 2 && isFuzzySubsequence(name, query) ? 25 : 0;
}

/** Orders parameters by match score, required flag, path-first priority, and alphabetical name. */
function compareScoredParams(
  left: { item: FusedCallParamSuggestion; score: number },
  right: { item: FusedCallParamSuggestion; score: number },
): number {
  if (right.score !== left.score) return right.score - left.score;
  if (left.item.required !== right.item.required) return left.item.required ? -1 : 1;
  // Surface path identifiers (e.g. `id`) ahead of query/body parameters when both share requiredness.
  const leftPath = left.item.location === "path" ? 0 : 1;
  const rightPath = right.item.location === "path" ? 0 : 1;
  return leftPath !== rightPath ? leftPath - rightPath : left.item.name.localeCompare(right.item.name);
}

/** Filters and ranks operation parameters for the active key prefix while omitting already-authored keys. */
export function filterFusedCallParamSuggestions(
  params: FusedCallParamSuggestion[],
  query: string,
  usedKeys: string[] = [],
  limit = 16,
): FusedCallParamSuggestion[] {
  // Non-positive caps return an empty list without doing work.
  if (limit <= 0) return [];
  const used = new Set(usedKeys);
  const needle = query.trim().toLowerCase();
  return params
    .filter((param) => !used.has(param.name))
    .map((item) => ({ item, score: scoreParamMatch(item, needle) }))
    .filter((entry) => entry.score > 0)
    .sort(compareScoredParams)
    .slice(0, limit)
    .map((entry) => entry.item);
}

/** Applies a chosen parameter suggestion inside `{ ... }`, scaffolding a typed value literal when absent. */
export function applyFusedCallParamCompletion(
  source: string,
  context: FusedCallParamsContext,
  param: FusedCallParamSuggestion,
): FusedCallCompletionResult {
  const formattedKey = VALID_JS_IDENT.test(param.name) ? param.name : JSON.stringify(param.name);
  // When renaming an existing key that already has `: value`, replace only the property name.
  if (context.hasColonAfter) {
    const nextValue = source.slice(0, context.tokenStart) + formattedKey + source.slice(context.tokenEnd);
    const caret = context.tokenStart + formattedKey.length;
    return { nextValue, nextSelection: { start: caret, end: caret, direction: "none" } };
  }

  const placeholder = VALUE_PLACEHOLDERS[param.valueKind];
  const trailingComma = context.needsTrailingComma ? "," : "";
  const prefix = `${formattedKey}: `;
  const nextValue = source.slice(0, context.tokenStart) + `${prefix}${placeholder}${trailingComma}` + source.slice(context.tokenEnd);
  const valueStart = context.tokenStart + prefix.length;
  // Select the placeholder literal so typing either an expression (`input.id`) or literal replaces it immediately.
  return {
    nextValue,
    nextSelection: { start: valueStart, end: valueStart + placeholder.length, direction: "none" },
  };
}
