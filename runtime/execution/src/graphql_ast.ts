export type GraphQLOperationKind = "query" | "mutation" | "subscription";

export interface GraphQLDocumentSummary {
  operationKind: GraphQLOperationKind;
  operationName?: string;
  rootFields: string[];
}

interface GqlToken {
  kind: "name" | "punct" | "string" | "number";
  value: string;
}

const GQL_NAME_RE = /[_A-Za-z][_0-9A-Za-z]*/y;
const GQL_NUMBER_RE = /-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?/y;
const GQL_PUNCT = new Set(["{", "}", "(", ")", ":", "=", "@", "$", "!", "[", "]", "..."]);

// Read a single-line or block GraphQL string token without executing any escapes.
function scanGqlString(source: string, start: number): { value: string; next: number } {
  // Block strings delimited by triple quotes run until the matching closing triple quote.
  if (source.startsWith('"""', start)) {
    const end = source.indexOf('"""', start + 3);
    // Unterminated block strings cannot describe a valid GraphQL document.
    if (end < 0) throw new Error("Unterminated GraphQL block string");
    return { value: source.slice(start + 3, end), next: end + 3 };
  }
  let pos = start + 1;
  while (pos < source.length) {
    const ch = source[pos++];
    // Skip escaped characters inside single-line quoted strings.
    if (ch === "\\") {
      pos += 1;
      continue;
    }
    // Stop at the matching closing quote.
    if (ch === '"') return { value: source.slice(start + 1, pos - 1), next: pos };
  }
  throw new Error("Unterminated GraphQL string");
}

// Advance past GraphQL whitespace, commas, and line comments.
function skipGqlTrivia(source: string, pos: number): number {
  let cursor = pos;
  while (cursor < source.length) {
    const ch = source[cursor];
    // GraphQL treats commas as insignificant whitespace alongside spaces, tabs, and newlines.
    if (ch === " " || ch === "\t" || ch === "\r" || ch === "\n" || ch === ",") {
      cursor += 1;
      continue;
    }
    // Line comments begin with '#' and extend to the next newline.
    if (ch === "#") {
      const nl = source.indexOf("\n", cursor + 1);
      cursor = nl < 0 ? source.length : nl + 1;
      continue;
    }
    break;
  }
  return cursor;
}

// Match one GraphQL token starting at a non-trivia cursor position.
function readGqlToken(source: string, pos: number): { token: GqlToken; next: number } {
  const ch = source[pos];
  // Quoted strings may appear in literal arguments or directive values.
  if (ch === '"') {
    const str = scanGqlString(source, pos);
    return { token: { kind: "string", value: str.value }, next: str.next };
  }
  // Spread syntax must be consumed before single-character punctuation.
  if (source.startsWith("...", pos)) {
    return { token: { kind: "punct", value: "..." }, next: pos + 3 };
  }
  // Single-character GraphQL structural punctuation tokens.
  if (GQL_PUNCT.has(ch)) {
    return { token: { kind: "punct", value: ch }, next: pos + 1 };
  }
  GQL_NAME_RE.lastIndex = pos;
  const nameMatch = GQL_NAME_RE.exec(source);
  // Identifiers cover keywords, operation names, field names, and aliases.
  if (nameMatch) return { token: { kind: "name", value: nameMatch[0] }, next: GQL_NAME_RE.lastIndex };
  GQL_NUMBER_RE.lastIndex = pos;
  const numMatch = GQL_NUMBER_RE.exec(source);
  // Numeric literals appear inside field or directive arguments.
  if (numMatch) return { token: { kind: "number", value: numMatch[0] }, next: GQL_NUMBER_RE.lastIndex };
  throw new Error(`Unexpected character "${ch}" in GraphQL document`);
}

// Tokenize a literal GraphQL operation document without external parser dependencies.
function tokenizeGraphQL(source: string): GqlToken[] {
  const tokens: GqlToken[] = [];
  let pos = skipGqlTrivia(source, 0);
  while (pos < source.length) {
    const { token, next } = readGqlToken(source, pos);
    tokens.push(token);
    pos = skipGqlTrivia(source, next);
  }
  return tokens;
}

// Skip a balanced delimiter pair such as (...) or {...} while preserving cursor position after close.
function skipBalanced(tokens: GqlToken[], start: number, open: string, close: string): number {
  let depth = 0;
  let pos = start;
  while (pos < tokens.length) {
    const tok = tokens[pos++];
    // Track nested delimiters inside complex argument objects or sub-selections.
    if (tok.kind === "punct" && tok.value === open) depth += 1;
    // Decrement nesting on matching closing delimiters so inner pairs don't terminate the outer span.
    else if (tok.kind === "punct" && tok.value === close) {
      depth -= 1;
      // Return immediately once the matching outer delimiter closes.
      if (depth === 0) return pos;
    }
  }
  throw new Error(`Unclosed "${open}" in GraphQL document`);
}

// Parse one directive annotation (@name or @name(...)) and return the next cursor.
function skipDirective(tokens: GqlToken[], start: number): number {
  let pos = start + 1;
  // Directives always require an identifier name after '@'.
  if (pos >= tokens.length || tokens[pos].kind !== "name") {
    throw new Error("Expected directive name in GraphQL document");
  }
  pos += 1;
  // Skip optional directive arguments when present.
  if (pos < tokens.length && tokens[pos].kind === "punct" && tokens[pos].value === "(") {
    return skipBalanced(tokens, pos, "(", ")");
  }
  return pos;
}

// Parse a single root selection entry, resolving aliased fields to their canonical root field name.
function parseRootSelection(tokens: GqlToken[], start: number, rootFields: string[]): number {
  const tok = tokens[start];
  // Inline or named fragment spreads are skipped over cleanly at the root selection level.
  if (tok.kind === "punct" && tok.value === "...") {
    return skipFragmentSpread(tokens, start + 1);
  }
  // Every non-fragment root selection must begin with a GraphQL field name or alias.
  if (tok.kind !== "name") throw new Error("Expected field name in GraphQL selection set");
  let pos = start + 1;
  let fieldName = tok.value;
  // Aliases use "alias: realField"; authorization and analytics bind to the real field name.
  if (pos < tokens.length && tokens[pos].kind === "punct" && tokens[pos].value === ":") {
    const real = tokens[pos + 1];
    // Reject missing field identifiers after an alias colon.
    if (!real || real.kind !== "name") throw new Error("Expected field name after GraphQL alias");
    fieldName = real.value;
    pos += 2;
  }
  rootFields.push(fieldName);
  return skipFieldTail(tokens, pos);
}

// Check whether the token at cursor matches the expected GraphQL punctuation value.
function isPunct(tokens: GqlToken[], pos: number, value: string): boolean {
  return pos < tokens.length && tokens[pos].kind === "punct" && tokens[pos].value === value;
}

// Check whether the token at cursor is a name token (optionally matching a specific word).
function isName(tokens: GqlToken[], pos: number, word?: string): boolean {
  // Out-of-bounds or non-identifier tokens can never match a GraphQL keyword or name.
  if (pos >= tokens.length || tokens[pos].kind !== "name") return false;
  return word === undefined || tokens[pos].value === word;
}

// Skip consecutive directives attached to an operation or selection node.
function skipDirectives(tokens: GqlToken[], start: number): number {
  let pos = start;
  while (isPunct(tokens, pos, "@")) pos = skipDirective(tokens, pos);
  return pos;
}

// Advance past a named or inline fragment spread inside a selection set.
function skipFragmentSpread(tokens: GqlToken[], start: number): number {
  let pos = start;
  // Inline fragments specify "on TypeName"; named fragment spreads consume just the fragment name.
  if (isName(tokens, pos, "on")) pos += 2;
  else if (isName(tokens, pos)) pos += 1;
  pos = skipDirectives(tokens, pos);
  // Inline fragments carry a nested selection set that must be skipped whole.
  return isPunct(tokens, pos, "{") ? skipBalanced(tokens, pos, "{", "}") : pos;
}

// Skip optional arguments, directives, and nested sub-selections attached to a root field.
function skipFieldTail(tokens: GqlToken[], start: number): number {
  // Skip balanced field argument list before checking directives.
  let pos = isPunct(tokens, start, "(") ? skipBalanced(tokens, start, "(", ")") : start;
  pos = skipDirectives(tokens, pos);
  // Skip nested selection sets so only root operation fields are reported.
  return isPunct(tokens, pos, "{") ? skipBalanced(tokens, pos, "{", "}") : pos;
}

const GQL_OP_KINDS = new Set<string>(["query", "mutation", "subscription"]);

// Parse the operation header (query/mutation/subscription, optional name, vars, directives).
function parseOperationHeader(tokens: GqlToken[]): {
  operationKind: GraphQLOperationKind;
  operationName?: string;
  bodyStart: number;
} {
  // Shorthand documents starting with '{' denote an anonymous query.
  if (isPunct(tokens, 0, "{")) return { operationKind: "query", bodyStart: 0 };
  const kindTok = tokens[0];
  // Require a valid GraphQL executable operation keyword.
  if (kindTok.kind !== "name" || !GQL_OP_KINDS.has(kindTok.value)) {
    throw new Error(`Unsupported GraphQL operation header "${kindTok.value}"`);
  }
  let pos = 1;
  let operationName: string | undefined;
  // Capture optional named operation identifier for trace reporting.
  if (isName(tokens, pos)) operationName = tokens[pos++].value;
  // Skip optional variable definitions block.
  if (isPunct(tokens, pos, "(")) pos = skipBalanced(tokens, pos, "(", ")");
  pos = skipDirectives(tokens, pos);
  return { operationKind: kindTok.value as GraphQLOperationKind, operationName, bodyStart: pos };
}

// Parse a literal GraphQL document to extract operation kind and root selection field names.
export function parseGraphQLDocument(source: string): GraphQLDocumentSummary {
  const tokens = tokenizeGraphQL(source);
  // Empty documents cannot declare a callable GraphQL operation.
  if (tokens.length === 0) throw new Error("Empty GraphQL document");
  const { operationKind, operationName, bodyStart } = parseOperationHeader(tokens);
  // Require an opening brace for the root selection set.
  if (bodyStart >= tokens.length || tokens[bodyStart].kind !== "punct" || tokens[bodyStart].value !== "{") {
    throw new Error("Expected root selection set '{' in GraphQL document");
  }
  const rootFields: string[] = [];
  let pos = bodyStart + 1;
  while (pos < tokens.length && !(tokens[pos].kind === "punct" && tokens[pos].value === "}")) {
    pos = parseRootSelection(tokens, pos, rootFields);
  }
  // Unclosed root selection sets are malformed and cannot be authorized safely.
  if (pos >= tokens.length) throw new Error("Unclosed root selection set in GraphQL document");
  return {
    operationKind,
    operationName,
    rootFields: [...new Set(rootFields)],
  };
}
