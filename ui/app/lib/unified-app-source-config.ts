// Static parser and header synchronizer for Fused v1 Capability App TypeScript source:
// `export default app("<name>", { version: "<semver>", ownerTeam?: "<slug>" }, () => { ... })`.

export interface FusedAppSourceHeader {
  name: string;
  version: string;
  ownerTeam?: string;
}

interface StringLiteralSpan {
  start: number;
  end: number;
  value: string;
}

interface AppHeaderLocation {
  nameSpan: StringLiteralSpan;
  optionsStart: number;
  optionsEnd: number;
  versionSpan: StringLiteralSpan;
  ownerTeamSpan?: StringLiteralSpan;
}

interface SourceProjections {
  commentFree: string;
  codeOnly: string;
}

interface TextReplacement {
  start: number;
  end: number;
  text: string;
}

const V1_MIGRATION_HINT = 'Use export default app("<name>", { version: "1.0.0" }, () => { ... }) from "@fused/unified-app".';
const MAX_TEMPLATE_DEPTH = 64;

/** Formats a string as an ECMAScript-safe double-quoted literal without line-separator hazards. */
function formatStringLiteral(value: string): string {
  return JSON.stringify(value).replace(/\u2028/g, "\\u2028").replace(/\u2029/g, "\\u2029");
}

/** Emits a ready-to-edit Fused v1 Capability App starter template using app() and useFunction(). */
export function renderStarterFusedAppSource(name = "my-app", version = "1.0.0", ownerTeam = ""): string {
  // Default empty inputs so newly opened blank editors immediately compile as valid Fused v1 source.
  const safeName = name.trim() || "my-app";
  const safeVersion = version.trim() || "1.0.0";
  const safeOwner = ownerTeam.trim();
  // Include ownerTeam only when explicitly provided to match Engine's strict app() options allowlist.
  const options = safeOwner
    ? `{ version: ${formatStringLiteral(safeVersion)}, ownerTeam: ${formatStringLiteral(safeOwner)} }`
    : `{ version: ${formatStringLiteral(safeVersion)} }`;
  // Bind `{ fused: _fused }` without `void fused;` so Engine's strict AST compiler accepts starter Apps immediately.
  return [
    'import * as z from "zod/mini";',
    'import { app, useFunction } from "@fused/unified-app";',
    "",
    '// Fused App: compose workspace services with fused.call("<service>:<operation>", ...).',
    `export default app(${formatStringLiteral(safeName)}, ${options}, () => {`,
    "  const run = useFunction({",
    `    description: ${formatStringLiteral(`Run ${safeName}.`)},`,
    "    input: z.object({}),",
    "    output: z.object({ ok: z.boolean() }),",
    '    idempotency: "off",',
    "    async execute(_input, { fused: _fused }) {",
    '      // Rename _fused to fused and type fused.call(" to autocomplete workspace operations, or insert from the operations panel.',
    '      // const result = await fused.call("service-name:operationName", {});',
    "      return { ok: true };",
    "    },",
    "  });",
    "",
    "  return { run };",
    "});",
  ].join("\n");
}

/** Replaces every non-newline character with a space so character offsets stay byte-aligned. */
function blankPreservingNewlines(text: string): string {
  return text.replace(/[^\r\n]/g, " ");
}

/** Advances past a single-line or block comment and masks it from both projections. */
function scanComment(source: string, pos: number, commentFree: string[], codeOnly: string[]): number {
  // Single-line comments run until the next line terminator without consuming the newline.
  if (source[pos + 1] === "/") {
    let end = pos + 2;
    while (end < source.length && source[end] !== "\n" && source[end] !== "\r") end++;
    const masked = blankPreservingNewlines(source.slice(pos, end));
    commentFree.push(masked);
    codeOnly.push(masked);
    return end;
  }
  const close = source.indexOf("*/", pos + 2);
  // Fail closed on unterminated block comments so hidden code cannot evade static header validation.
  if (close === -1) throw new Error("Unterminated block comment in app source.");
  const end = close + 2;
  const masked = blankPreservingNewlines(source.slice(pos, end));
  commentFree.push(masked);
  codeOnly.push(masked);
  return end;
}

/** Advances past a single- or double-quoted literal, preserving commentFree while masking codeOnly to line end. */
function scanQuotedString(source: string, pos: number, commentFree: string[], codeOnly: string[]): number {
  const quote = source[pos];
  let end = pos + 1;
  while (end < source.length) {
    const ch = source[end];
    // Skip escaped characters so escaped quotes never terminate the literal prematurely.
    if (ch === "\\") {
      end = Math.min(end + 2, source.length);
      continue;
    }
    // Stop at line breaks without throwing so mid-edit body strings (like `fused.call("stripe:`) do not break header sync;
    // header literals themselves still fail closed in parseStaticStringLiteral.
    if (ch === "\n" || ch === "\r") break;
    if (ch === quote) {
      end++;
      break;
    }
    end++;
  }
  const literal = source.slice(pos, end);
  commentFree.push(literal);
  codeOnly.push(blankPreservingNewlines(literal));
  return end;
}

/** Reports whether a `/` at the end of scanned code can begin a JS regex literal instead of division. */
function canStartRegexLiteral(codeOnly: string[]): boolean {
  const joined = codeOnly.join("").trimEnd();
  // Start of file admits a leading regex literal.
  if (!joined) return true;
  const last = joined[joined.length - 1];
  // Operators, delimiters, and statement terminators precede regex literals rather than division.
  if ("([{:;,=!?&|+-*%^~<>".includes(last)) return true;
  return /\b(?:return|throw|case|in|of|typeof|void|delete|await|yield)$/.test(joined);
}

/** Advances past a regex body once `/` is known to start a regex literal, returning closing index or -1. */
function findRegexCloseIndex(source: string, pos: number): number {
  let end = pos + 1;
  let inClass = false;
  while (end < source.length) {
    const ch = source[end];
    // Regex literals cannot span raw line breaks; fall back to ordinary `/` division scanning.
    if (ch === "\n" || ch === "\r") return -1;
    // Preserve escaped slashes and brackets inside the regex pattern.
    if (ch === "\\") {
      end += 2;
      continue;
    }
    if (ch === "[") inClass = true;
    else if (ch === "]") inClass = false;
    else if (ch === "/" && !inClass) return end + 1;
    end++;
  }
  return -1;
}

/** Scans a single-line regex literal if validly terminated; returns -1 to fall back to division otherwise. */
function tryScanRegexLiteral(source: string, pos: number, commentFree: string[], codeOnly: string[]): number {
  let end = findRegexCloseIndex(source, pos);
  if (end === -1) return -1;
  while (end < source.length && /[a-z]/i.test(source[end])) end++;
  const literal = source.slice(pos, end);
  commentFree.push(literal);
  codeOnly.push(blankPreservingNewlines(literal));
  return end;
}

/** Scans a template literal while keeping nested `${...}` expressions visible as real code. */
function scanTemplateLiteral(
  source: string,
  pos: number,
  commentFree: string[],
  codeOnly: string[],
  depth: number,
): number {
  // Bound nested template expression depth to avoid pathological recursion on malformed input.
  if (depth > MAX_TEMPLATE_DEPTH) throw new Error("Template literal nesting exceeds the supported depth.");
  commentFree.push("`");
  codeOnly.push(" ");
  let index = pos + 1;
  while (index < source.length) {
    const ch = source[index];
    // Preserve escape sequences inside template chunks while keeping them masked from codeOnly.
    if (ch === "\\") {
      const escaped = source.slice(index, Math.min(index + 2, source.length));
      commentFree.push(escaped);
      codeOnly.push(blankPreservingNewlines(escaped));
      index += escaped.length;
      continue;
    }
    // Closing backtick ends this template literal.
    if (ch === "`") {
      commentFree.push("`");
      codeOnly.push(" ");
      return index + 1;
    }
    // Template interpolations execute TypeScript code and must remain scanned in codeOnly.
    if (ch === "$" && source[index + 1] === "{") {
      commentFree.push("${");
      codeOnly.push("${");
      index = scanCodeSegment(source, index + 2, commentFree, codeOnly, true, depth + 1);
      continue;
    }
    commentFree.push(ch);
    codeOnly.push(ch === "\n" || ch === "\r" ? ch : " ");
    index++;
  }
  throw new Error("Unterminated template literal in app source.");
}

/** Attempts to scan one non-code token (comment, regex, string, or template) starting at pos; returns -1 for plain code. */
function tryScanSpecialToken(
  source: string,
  pos: number,
  commentFree: string[],
  codeOnly: string[],
  depth: number,
): number {
  const ch = source[pos];
  // Mask comments so commented examples never claim header authority.
  if (ch === "/" && (source[pos + 1] === "/" || source[pos + 1] === "*")) {
    return scanComment(source, pos, commentFree, codeOnly);
  }
  // Mask regex literals in expression positions so embedded quotes like `/"/` never mis-tokenize strings.
  if (ch === "/" && canStartRegexLiteral(codeOnly)) {
    const nextPos = tryScanRegexLiteral(source, pos, commentFree, codeOnly);
    if (nextPos !== -1) return nextPos;
  }
  // Mask quoted strings in codeOnly while keeping them intact in commentFree for static literal reads.
  if (ch === '"' || ch === "'") return scanQuotedString(source, pos, commentFree, codeOnly);
  // Scan template literals recursively so expressions inside `${...}` remain visible to retired-API checks.
  if (ch === "`") return scanTemplateLiteral(source, pos, commentFree, codeOnly, depth);
  return -1;
}

/** Scans TypeScript source until EOF or the matching `}` of a template interpolation expression. */
function scanCodeSegment(
  source: string,
  start: number,
  commentFree: string[],
  codeOnly: string[],
  stopOnCloseBrace: boolean,
  depth: number,
): number {
  let pos = start;
  let braceDepth = 0;
  while (pos < source.length) {
    const nextPos = tryScanSpecialToken(source, pos, commentFree, codeOnly, depth);
    if (nextPos !== -1) {
      pos = nextPos;
      continue;
    }
    const ch = source[pos];
    commentFree.push(ch);
    codeOnly.push(ch);
    pos++;
    // Track brace nesting only when locating the closing `}` of a template interpolation.
    if (!stopOnCloseBrace) continue;
    if (ch === "{") braceDepth++;
    else if (ch === "}") {
      if (braceDepth === 0) return pos;
      braceDepth--;
    }
  }
  // An interpolation expression that reaches EOF without its closing brace is invalid TypeScript.
  if (stopOnCloseBrace) throw new Error("Unterminated template expression in app source.");
  return pos;
}

/** Builds offset-aligned comment-free and code-only projections without executing TypeScript. */
function scanSourceProjections(source: string): SourceProjections {
  const commentFree: string[] = [];
  const codeOnly: string[] = [];
  scanCodeSegment(source, 0, commentFree, codeOnly, false, 0);
  return { commentFree: commentFree.join(""), codeOnly: codeOnly.join("") };
}

/** Skips ASCII and Unicode whitespace starting at index. */
function skipWhitespace(text: string, index: number): number {
  let pos = index;
  while (pos < text.length && /\s/.test(text[pos])) pos++;
  return pos;
}

/** Skips a balanced TypeScript generic argument list `<...>` if present before `(`. */
function skipGenericArgs(codeOnly: string, start: number): number {
  // Non-generic calls advance directly to the opening parenthesis.
  if (codeOnly[start] !== "<") return start;
  let depth = 0;
  for (let index = start; index < codeOnly.length; index++) {
    const ch = codeOnly[index];
    if (ch === "<") depth++;
    else if (ch === ">") {
      depth--;
      // Returning immediately after the matching `>` positions the caller at the call's `(`.
      if (depth === 0) return index + 1;
    } else if (ch === ";") {
      return -1;
    }
  }
  return -1;
}

/** Decodes a static single- or double-quoted JS/TS string literal at start without eval. */
function parseStaticStringLiteral(text: string, start: number): StringLiteralSpan {
  const quote = text[start];
  // Static header metadata admits only single- or double-quoted string literals.
  if (quote !== '"' && quote !== "'") {
    throw new Error("Expected a static string literal.");
  }
  let index = start + 1;
  let value = "";
  while (index < text.length) {
    const ch = text[index];
    // Decode standard JS escape sequences explicitly so values round-trip identically to TS parsing.
    if (ch === "\\") {
      const next = text[index + 1];
      if (next === undefined) throw new Error("Unterminated string escape.");
      const decoded = decodeEscapeSequence(text, index + 1);
      value += decoded.char;
      index = decoded.nextIndex;
      continue;
    }
    if (ch === "\n" || ch === "\r") throw new Error("Unterminated string literal.");
    if (ch === quote) return { start, end: index + 1, value };
    value += ch;
    index++;
  }
  throw new Error("Unterminated string literal.");
}

/** Decodes one JS string escape sequence starting immediately after the backslash. */
function decodeEscapeSequence(text: string, index: number): { char: string; nextIndex: number } {
  const ch = text[index];
  // Handle single-character standard escapes directly.
  const simple: Record<string, string> = {
    '"': '"',
    "'": "'",
    "\\": "\\",
    n: "\n",
    r: "\r",
    t: "\t",
    b: "\b",
    f: "\f",
    v: "\v",
    "0": "\0",
  };
  if (Object.hasOwn(simple, ch)) return { char: simple[ch], nextIndex: index + 1 };
  // Handle `\xHH` two-digit hexadecimal escapes.
  if (ch === "x") {
    const hex = text.slice(index + 1, index + 3);
    if (!/^[0-9a-fA-F]{2}$/.test(hex)) throw new Error("Invalid hex escape in string literal.");
    return { char: String.fromCharCode(Number.parseInt(hex, 16)), nextIndex: index + 3 };
  }
  // Handle `\uHHHH` and `\u{H...}` Unicode escapes.
  if (ch === "u") {
    if (text[index + 1] === "{") {
      const close = text.indexOf("}", index + 2);
      const hex = close === -1 ? "" : text.slice(index + 2, close);
      if (!/^[0-9a-fA-F]+$/.test(hex)) throw new Error("Invalid Unicode escape in string literal.");
      const codePoint = Number.parseInt(hex, 16);
      if (codePoint > 0x10ffff) throw new Error("Unicode escape out of range in string literal.");
      return { char: String.fromCodePoint(codePoint), nextIndex: close + 1 };
    }
    const hex = text.slice(index + 1, index + 5);
    if (!/^[0-9a-fA-F]{4}$/.test(hex)) throw new Error("Invalid Unicode escape in string literal.");
    return { char: String.fromCharCode(Number.parseInt(hex, 16)), nextIndex: index + 5 };
  }
  // Unknown non-special escapes evaluate to the escaped character itself in ECMAScript.
  return { char: ch, nextIndex: index + 1 };
}

/** Reads an unquoted identifier or quoted literal object property key at start. */
function parseObjectPropertyKey(text: string, start: number): { key: string; nextIndex: number } {
  // Quoted keys such as `"version"` are valid static option names alongside bare identifiers.
  if (text[start] === '"' || text[start] === "'") {
    const parsed = parseStaticStringLiteral(text, start);
    return { key: parsed.value, nextIndex: parsed.end };
  }
  const match = /^[A-Za-z_$][A-Za-z0-9_$]*/.exec(text.slice(start));
  // Computed keys or syntax errors fail closed rather than guessing property identity.
  if (!match) throw new Error("Expected a literal property name in app(...) options.");
  return { key: match[0], nextIndex: start + match[0].length };
}

/** Locates the single `export default app(...)` opening argument index while rejecting retired APIs. */
function findAppCallArgsStart(codeOnly: string): number {
  // Reject retired v0 app builders fail-closed with direct v1 migration instructions.
  if (/\bbuildUnifiedApp\b/.test(codeOnly)) {
    throw new Error(`buildUnifiedApp is no longer supported. ${V1_MIGRATION_HINT}`);
  }
  // Reject retired external config exports even if placed alongside a v1 app declaration.
  if (/\bexport\s+const\s+fusedConfig\b/.test(codeOnly)) {
    throw new Error(`fusedConfig is no longer supported. ${V1_MIGRATION_HINT}`);
  }
  const argsStarts: number[] = [];
  for (const match of codeOnly.matchAll(/\bexport\s+default\s+app\b/g)) {
    let pos = skipWhitespace(codeOnly, match.index! + match[0].length);
    pos = skipGenericArgs(codeOnly, pos);
    // Unterminated generic arguments cannot form a valid static app() call.
    if (pos < 0) continue;
    pos = skipWhitespace(codeOnly, pos);
    // Only direct `export default app(...)` invocations own inline app metadata.
    if (codeOnly[pos] === "(") argsStarts.push(pos + 1);
  }
  // Require exactly one default app() call so form and code share one unambiguous header owner.
  if (argsStarts.length !== 1) {
    throw new Error(`Use one export default app("<name>", { version: "1.0.0" }, () => { ... }) declaration.`);
  }
  return argsStarts[0];
}

/** Parses one static `key: "literal"` property entry inside `app(...)` options and validates its key. */
function parseAppOptionEntry(
  commentFree: string,
  pos: number,
  seenKeys: Set<string>,
): { key: "version" | "ownerTeam"; valueSpan: StringLiteralSpan } {
  // Reject spreads fail-closed so hidden runtime properties cannot alter reviewed metadata.
  if (commentFree.slice(pos, pos + 3) === "...") {
    throw new Error("Use explicit app(...) options instead of an object spread.");
  }
  const { key, nextIndex } = parseObjectPropertyKey(commentFree, pos);
  // Reject duplicate keys so UI form sync and Engine AST analysis always agree.
  if (seenKeys.has(key)) throw new Error(`Duplicate option "${key}" in app(...) options.`);
  seenKeys.add(key);

  let cursor = skipWhitespace(commentFree, nextIndex);
  // Require explicit `key: "literal"` property assignments (no shorthand variables).
  if (commentFree[cursor] !== ":") throw new Error(`Expected ':' after option "${key}" in app(...) options.`);
  cursor = skipWhitespace(commentFree, cursor + 1);
  let valueSpan: StringLiteralSpan;
  try {
    valueSpan = parseStaticStringLiteral(commentFree, cursor);
  } catch {
    throw new Error(`Option "${key}" in app(...) must be a static string literal.`);
  }
  // Permit strictly `version` and optional non-empty `ownerTeam` matching Engine's capability compiler.
  if (key === "version") return { key, valueSpan };
  if (key === "ownerTeam") {
    if (!valueSpan.value.trim()) throw new Error('Option "ownerTeam" must be a non-empty team slug or omitted.');
    return { key, valueSpan };
  }
  throw new Error(`Option "${key}" is not allowed in app(...) options; only "version" and "ownerTeam" are supported.`);
}

/** Validates closing delimiter, trailing token, and required version after reading all options properties. */
function finalizeAppOptionsObject(
  commentFree: string,
  pos: number,
  versionSpan?: StringLiteralSpan,
  ownerTeamSpan?: StringLiteralSpan,
): { optionsEnd: number; versionSpan: StringLiteralSpan; ownerTeamSpan?: StringLiteralSpan } {
  // Fail closed when the options object literal is incomplete or followed by an expression.
  if (commentFree[pos] !== "}") throw new Error("Complete the app(...) options object in Code.");
  const optionsEnd = pos + 1;
  const afterOptions = skipWhitespace(commentFree, optionsEnd);
  if (commentFree[afterOptions] !== "," && commentFree[afterOptions] !== ")") {
    throw new Error("app(...) options must be a literal object, not an expression.");
  }
  // Every Fused v1 App header must declare a version property.
  if (!versionSpan) throw new Error('Add version: "1.0.0" inside app(...) options.');
  return { optionsEnd, versionSpan, ownerTeamSpan };
}

/** Parses `{ version: "...", ownerTeam?: "..." }` and enforces Engine's strict option allowlist. */
function parseAppOptionsObject(
  commentFree: string,
  optionsStart: number,
): { optionsEnd: number; versionSpan: StringLiteralSpan; ownerTeamSpan?: StringLiteralSpan } {
  // Second argument to app(...) must be a static object literal.
  if (commentFree[optionsStart] !== "{") {
    throw new Error("Second argument to app(...) must be an options object literal.");
  }
  let pos = skipWhitespace(commentFree, optionsStart + 1);
  const seenKeys = new Set<string>();
  let versionSpan: StringLiteralSpan | undefined;
  let ownerTeamSpan: StringLiteralSpan | undefined;

  while (pos < commentFree.length && commentFree[pos] !== "}") {
    const entry = parseAppOptionEntry(commentFree, pos, seenKeys);
    if (entry.key === "version") versionSpan = entry.valueSpan;
    else ownerTeamSpan = entry.valueSpan;

    pos = skipWhitespace(commentFree, entry.valueSpan.end);
    // Accept comma separator (including optional trailing comma) or closing brace.
    if (commentFree[pos] === ",") {
      pos = skipWhitespace(commentFree, pos + 1);
      continue;
    }
    if (commentFree[pos] === "}") break;
    throw new Error(`Expected ',' or '}' after option "${entry.key}" in app(...) options.`);
  }
  return finalizeAppOptionsObject(commentFree, pos, versionSpan, ownerTeamSpan);
}

/** Parses the static `export default app("<name>", { version, ownerTeam? }, ...)` header spans. */
function locateAppHeader(source: string): AppHeaderLocation {
  const { commentFree, codeOnly } = scanSourceProjections(source);
  const argsStart = findAppCallArgsStart(codeOnly);
  const nameStart = skipWhitespace(commentFree, argsStart);
  let nameSpan: StringLiteralSpan;
  try {
    nameSpan = parseStaticStringLiteral(commentFree, nameStart);
  } catch {
    throw new Error("First argument to app(...) must be a static string literal name.");
  }
  const commaPos = skipWhitespace(commentFree, nameSpan.end);
  // Require a comma separating the app name from its options object.
  if (commentFree[commaPos] !== ",") {
    throw new Error('Pass { version: "1.0.0" } as the second argument to app(...).');
  }
  const optionsStart = skipWhitespace(commentFree, commaPos + 1);
  const { optionsEnd, versionSpan, ownerTeamSpan } = parseAppOptionsObject(commentFree, optionsStart);
  return { nameSpan, optionsStart, optionsEnd, versionSpan, ownerTeamSpan };
}

/** Reads Fused v1 app header metadata without executing code or modifying the editor buffer. */
export function readUnifiedAppSourceConfig(source: string): FusedAppSourceHeader {
  const header = locateAppHeader(source);
  const result: FusedAppSourceHeader = {
    name: header.nameSpan.value,
    version: header.versionSpan.value,
  };
  // Include ownerTeam only when declared so omitted ownership remains distinct from an empty string.
  if (header.ownerTeamSpan) result.ownerTeam = header.ownerTeamSpan.value;
  return result;
}

/** Extracts normalized header fields from either camelCase or snake_case form metadata objects. */
function desiredHeaderFromMetadata(metadata: Record<string, unknown>): { name: string; version: string; ownerTeam: string } {
  const name = typeof metadata.name === "string" ? metadata.name.trim() : "";
  const version = typeof metadata.version === "string" ? metadata.version.trim() : "";
  // Accept both `ownerTeam` (TS header form) and `owner_team` (config document form) cleanly.
  const rawOwner = typeof metadata.ownerTeam === "string"
    ? metadata.ownerTeam
    : typeof metadata.owner_team === "string"
      ? metadata.owner_team
      : "";
  return { name, version, ownerTeam: rawOwner.trim() };
}

/** Applies disjoint source replacements from right to left so earlier offsets never shift. */
function applyReplacements(source: string, replacements: TextReplacement[]): string {
  const sorted = [...replacements].sort((left, right) => right.start - left.start);
  let next = source;
  for (const replacement of sorted) {
    next = next.slice(0, replacement.start) + replacement.text + next.slice(replacement.end);
  }
  return next;
}

/** Builds minimal surgical header replacements while leaving body, strings, and comments untouched. */
function buildHeaderReplacements(
  header: AppHeaderLocation,
  desired: { name: string; version: string; ownerTeam: string },
): TextReplacement[] {
  const currentOwner = header.ownerTeamSpan?.value ?? "";
  const replacements: TextReplacement[] = [];
  // Update the name literal in place only when the app name changed.
  if (header.nameSpan.value !== desired.name) {
    replacements.push({ start: header.nameSpan.start, end: header.nameSpan.end, text: formatStringLiteral(desired.name) });
  }
  // Rewrite only the options object span when adding or removing the optional ownerTeam key.
  if (Boolean(header.ownerTeamSpan) !== Boolean(desired.ownerTeam)) {
    const formattedOptions = desired.ownerTeam
      ? `{ version: ${formatStringLiteral(desired.version)}, ownerTeam: ${formatStringLiteral(desired.ownerTeam)} }`
      : `{ version: ${formatStringLiteral(desired.version)} }`;
    replacements.push({ start: header.optionsStart, end: header.optionsEnd, text: formattedOptions });
    return replacements;
  }
  // Preserve surrounding comments and layout inside `{ ... }` when ownerTeam presence did not change.
  if (header.versionSpan.value !== desired.version) {
    replacements.push({ start: header.versionSpan.start, end: header.versionSpan.end, text: formatStringLiteral(desired.version) });
  }
  if (header.ownerTeamSpan && currentOwner !== desired.ownerTeam) {
    replacements.push({ start: header.ownerTeamSpan.start, end: header.ownerTeamSpan.end, text: formatStringLiteral(desired.ownerTeam) });
  }
  return replacements;
}

/** Projects form metadata into `export default app(...)` while preserving comments, strings, and body indentation. */
export function unifiedAppSourceView(
  source: string,
  metadata: Record<string, unknown> | FusedAppSourceHeader,
): { source: string; error: string } {
  // Pending or cleared editors must not be overwritten with a partial header fragment.
  if (!source.trim()) return { source, error: "" };
  try {
    const header = locateAppHeader(source);
    const desired = desiredHeaderFromMetadata(metadata as Record<string, unknown>);
    const replacements = buildHeaderReplacements(header, desired);
    // Identical header values return the exact buffer untouched so custom spacing, quotes, and caret survive.
    if (replacements.length === 0) return { source, error: "" };
    return { source: applyReplacements(source, replacements), error: "" };
  } catch (cause) {
    // Incomplete or retired source stays visible for user correction instead of being overwritten by form state.
    return { source, error: `Config could not be synchronized: ${String(cause)}` };
  }
}
