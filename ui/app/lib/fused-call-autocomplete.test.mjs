import assert from "node:assert/strict";
import test from "node:test";
import {
  applyFusedCallCompletion,
  assignCanonicalCallServiceSlugs,
  canonicalCallServiceSlug,
  detectFusedCallContext,
  filterFusedCallSuggestions,
  formatFusedCallId,
  insertFusedCallSnippetAtCursor,
  parseFusedCallQuery,
  planFusedCallSearchRequests,
} from "./fused-call-autocomplete.ts";
import { resolveCallOperationTarget, splitCallIdTarget } from "./fused-call-param-contracts.ts";

const sampleServices = [
  { serviceId: "svc-stripe", serviceSlug: "stripe", serviceName: "Stripe", canonicalRef: "@stripe/stripe", version: "2024-06" },
  { serviceId: "svc-billing", serviceSlug: "acme-billing", serviceName: "Acme Billing", canonicalRef: "@acme/acme-billing", version: "v1" },
  { serviceId: "svc-github", serviceSlug: "github", serviceName: "GitHub", canonicalRef: "@github/github", version: "v3" },
];

const sampleSuggestions = [
  {
    callId: "stripe:createRefund",
    serviceSlug: "stripe",
    serviceName: "Stripe",
    serviceRef: "@stripe/stripe",
    operationName: "createRefund",
    method: "POST",
    path: "/v1/refunds",
    description: "Refund an invoice or charge payment",
  },
  {
    callId: "stripe:getInvoice",
    serviceSlug: "stripe",
    serviceName: "Stripe",
    serviceRef: "@stripe/stripe",
    operationName: "getInvoice",
    method: "GET",
    path: "/v1/invoices/{invoice}",
    description: "Retrieve an invoice by ID",
    selected: true,
  },
  {
    callId: "stripe:listCustomers",
    serviceSlug: "stripe",
    serviceName: "Stripe",
    serviceRef: "@stripe/stripe",
    operationName: "listCustomers",
    method: "GET",
    path: "/v1/customers",
    description: "List customer records",
  },
  {
    callId: "acme-billing:refundInvoice",
    serviceSlug: "acme-billing",
    serviceName: "Acme Billing",
    serviceRef: "@acme/acme-billing",
    operationName: "refundInvoice",
    method: "POST",
    path: "/invoices/{id}/refund",
    description: "Issue a full or partial invoice refund",
  },
  {
    callId: "github:listRepositories",
    serviceSlug: "github",
    serviceName: "GitHub",
    serviceRef: "@github/github",
    operationName: "listRepositories",
    method: "GET",
    path: "/user/repos",
    description: "List repositories accessible to the authenticated user",
  },
];

/** Locates a unique `|` caret marker inside a fixture string and returns clean source plus cursor index. */
function withCaret(template) {
  const index = template.indexOf("|");
  assert.notEqual(index, -1, "fixture must contain a | caret marker");
  return { source: template.slice(0, index) + template.slice(index + 1), cursor: index };
}

/** Extracts the exact text covered by a completion result's selection range. */
function selectedText(result) {
  return result.nextValue.slice(result.nextSelection.start, result.nextSelection.end);
}

// Canonical slug extraction strips optional @publisher/ prefixes for flat-catalog addressing.
test("canonicalCallServiceSlug normalizes bare and provider-qualified service identifiers", () => {
  assert.equal(canonicalCallServiceSlug("@stripe/stripe"), "stripe");
  assert.equal(canonicalCallServiceSlug("@Acme/Acme-Billing"), "acme-billing");
  assert.equal(canonicalCallServiceSlug("  GitHub  "), "github");
  assert.equal(canonicalCallServiceSlug(""), "");
});

// Detection recognizes double/single quotes, whitespace/newlines, args detection, and ignores comments and other args.
test("detectFusedCallContext handles quotes, multiline calls, comments, and second arguments", () => {
  const doubleQuoted = withCaret('const res = await fused.call("stripe:ref|');
  assert.deepEqual(detectFusedCallContext(doubleQuoted.source, doubleQuoted.cursor), {
    query: "stripe:ref",
    quote: '"',
    tokenStart: 30,
    tokenEnd: 40,
    hasClosingQuote: false,
    hasClosingParen: false,
    hasArgsObject: false,
  });

  const singleWithArgs = withCaret("const res = await fused.call(\n  'stripe:get|Invoice', { id: 'inv_1' }\n);");
  const ctx = detectFusedCallContext(singleWithArgs.source, singleWithArgs.cursor);
  assert.ok(ctx);
  assert.equal(ctx.quote, "'");
  assert.equal(ctx.query, "stripe:get");
  assert.equal(ctx.hasClosingQuote, true);
  assert.equal(ctx.hasArgsObject, true);
  assert.equal(singleWithArgs.source.slice(ctx.tokenStart, ctx.tokenEnd), "stripe:getInvoice");

  // Explicit Ctrl+Space right after `fused.call(` activates even before typing an opening quote.
  const atParen = withCaret("await fused.call(|)");
  assert.equal(detectFusedCallContext(atParen.source, atParen.cursor), null);
  const unquoted = detectFusedCallContext(atParen.source, atParen.cursor, true);
  assert.ok(unquoted);
  assert.equal(unquoted.needsOpeningQuote, true);
  assert.equal(unquoted.hasClosingParen, true);

  // Comments, second arguments, template text, and non-fused receivers must never trigger autocomplete.
  for (const fixture of [
    '// await fused.call("stripe:|")',
    '/* await fused.call("stripe:|") */',
    'const x = await fused.call("stripe:getInvoice", "inv_|")',
    'const x = await notfused.call("stripe:|")',
    'const msg = `fused.call("stripe:|")`;',
    'const plain = "stripe:|";',
  ]) {
    const sample = withCaret(fixture);
    assert.equal(detectFusedCallContext(sample.source, sample.cursor), null, `should ignore: ${fixture}`);
    assert.equal(detectFusedCallContext(sample.source, sample.cursor, true), null, `Ctrl+Space should ignore: ${fixture}`);
  }

  // Real code inside a template interpolation still triggers autocomplete normally.
  const inTemplateExpr = withCaret('const out = `${await fused.call("stripe:|")}`;');
  const templateCtx = detectFusedCallContext(inTemplateExpr.source, inTemplateExpr.cursor);
  assert.ok(templateCtx);
  assert.equal(templateCtx.query, "stripe:");
});

// Query planning supports "stripe:", "stripe:refund", and bare fuzzy text queries cleanly against searchEndpoints.
test("parseFusedCallQuery and planFusedCallSearchRequests support trailing colon, service:op, and bare fuzzy queries", () => {
  // 1. Trailing colon `"stripe:"` filters strictly to matching stripe service(s) with blank `q: ""`.
  assert.deepEqual(parseFusedCallQuery("stripe:"), {
    raw: "stripe:",
    hasColon: true,
    serviceFilter: "stripe",
    operationQuery: "",
  });
  assert.deepEqual(
    planFusedCallSearchRequests(sampleServices, "stripe:").map((req) => [req.service.serviceSlug, req.q]),
    [["stripe", ""]],
  );

  // 2. Service + operation `"stripe:refund"` filters to stripe and passes `"refund"` to searchEndpoints.
  assert.deepEqual(parseFusedCallQuery("stripe:refund"), {
    raw: "stripe:refund",
    hasColon: true,
    serviceFilter: "stripe",
    operationQuery: "refund",
  });
  assert.deepEqual(
    planFusedCallSearchRequests(sampleServices, "stripe:refund").map((req) => [req.service.serviceSlug, req.q]),
    [["stripe", "refund"]],
  );

  // 3. Bare fuzzy text `"refund invoice"` searches across all enabled workspace services.
  assert.deepEqual(parseFusedCallQuery("refund invoice"), {
    raw: "refund invoice",
    hasColon: false,
    serviceFilter: "",
    operationQuery: "refund invoice",
  });
  assert.deepEqual(
    planFusedCallSearchRequests(sampleServices, "refund invoice").map((req) => [req.service.serviceSlug, req.q]),
    [
      ["stripe", "refund invoice"],
      ["acme-billing", "refund invoice"],
      ["github", "refund invoice"],
    ],
  );

  // Single-token service prefix `"str"` browses matching service with `q: ""` while searching others with `"str"`.
  assert.deepEqual(
    planFusedCallSearchRequests(sampleServices, "str").map((req) => [req.service.serviceSlug, req.q]),
    [
      ["stripe", ""],
      ["acme-billing", "str"],
      ["github", "str"],
    ],
  );
});

// Filtering handles "stripe:", "stripe:refund", and bare fuzzy text "refund invoice" while ranking deterministically.
test("filterFusedCallSuggestions filters and ranks stripe:, stripe:refund, and bare fuzzy queries", () => {
  // 1. `"stripe:"` lists only Stripe operations, placing picker-selected operations first.
  const stripeAll = filterFusedCallSuggestions(sampleSuggestions, "stripe:", 10);
  assert.deepEqual(
    stripeAll.map((item) => item.callId),
    ["stripe:getInvoice", "stripe:createRefund", "stripe:listCustomers"],
  );

  // 2. `"stripe:refund"` narrows strictly to Stripe operations matching "refund".
  const stripeRefund = filterFusedCallSuggestions(sampleSuggestions, "stripe:refund", 10);
  assert.deepEqual(
    stripeRefund.map((item) => item.callId),
    ["stripe:createRefund"],
  );

  // 3. Bare fuzzy text `"refund invoice"` matches operations across services via name, path, and description.
  const fuzzyRefundInvoice = filterFusedCallSuggestions(sampleSuggestions, "refund invoice", 10);
  assert.deepEqual(
    fuzzyRefundInvoice.map((item) => item.callId),
    ["acme-billing:refundInvoice", "stripe:createRefund"],
  );

  // Deduplication merges richer endpoint metadata and preserves `selected: true` from the picker.
  const deduped = filterFusedCallSuggestions(
    [
      { callId: "stripe:createRefund", serviceSlug: "stripe", operationName: "createRefund", selected: true },
      sampleSuggestions[0],
    ],
    "stripe:createRefund",
    5,
  );
  assert.equal(deduped.length, 1);
  assert.equal(deduped[0].selected, true);
  assert.equal(deduped[0].method, "POST");
  assert.equal(deduped[0].path, "/v1/refunds");
});

// Applying a completion inserts params when missing, avoids duplicate parens, and preserves existing args.
test("applyFusedCallCompletion scaffolds args and positions caret inside { ... } cleanly", () => {
  // Unclosed string without args scaffolds `, { /* params */ })` and selects `/* params */`.
  const open = withCaret('const res = await fused.call("str|');
  const openCtx = detectFusedCallContext(open.source, open.cursor);
  const openResult = applyFusedCallCompletion(open.source, openCtx, sampleSuggestions[0]);
  assert.equal(openResult.nextValue, 'const res = await fused.call("stripe:createRefund", { /* params */ })');
  assert.equal(selectedText(openResult), "/* params */");

  // Auto-closed `fused.call("str|")` reuses the closing `)` instead of emitting `))`.
  const closed = withCaret('await fused.call("str|")');
  const closedCtx = detectFusedCallContext(closed.source, closed.cursor);
  const closedResult = applyFusedCallCompletion(closed.source, closedCtx, sampleSuggestions[0]);
  assert.equal(closedResult.nextValue, 'await fused.call("stripe:createRefund", { /* params */ })');
  assert.equal(selectedText(closedResult), "/* params */");

  // Required parameter metadata scaffolds explicit keys and selects the first value literal.
  const withReq = applyFusedCallCompletion(closed.source, closedCtx, {
    ...sampleSuggestions[0],
    requiredParams: ["charge", "amount-cents"],
  });
  assert.equal(withReq.nextValue, 'await fused.call("stripe:createRefund", { charge: "", "amount-cents": "" })');
  assert.equal(selectedText(withReq), '""');

  // Existing second argument keeps authored params untouched and updates only the call ID.
  const withArgs = withCaret('await fused.call("stripe:old|", { invoice: input.id })');
  const argsCtx = detectFusedCallContext(withArgs.source, withArgs.cursor);
  const argsResult = applyFusedCallCompletion(withArgs.source, argsCtx, sampleSuggestions[1]);
  assert.equal(argsResult.nextValue, 'await fused.call("stripe:getInvoice", { invoice: input.id })');

  // Unquoted Ctrl+Space completion wraps the call ID in quotes automatically.
  const atParen = withCaret("await fused.call(|)");
  const parenCtx = detectFusedCallContext(atParen.source, atParen.cursor, true);
  const parenResult = applyFusedCallCompletion(atParen.source, parenCtx, sampleSuggestions[0]);
  assert.equal(parenResult.nextValue, 'await fused.call("stripe:createRefund", { /* params */ })');
  assert.equal(selectedText(parenResult), "/* params */");
});

// Click-to-insert respects indentation, statement boundaries, and expression positions cleanly.
test("insertFusedCallSnippetAtCursor preserves indentation and places caret inside { ... }", () => {
  // Indented blank line keeps its exact indentation and adds a trailing semicolon.
  const blankLine = withCaret("    async execute(_input, { fused }) {\n      |\n      return { ok: true };\n    }");
  const blankResult = insertFusedCallSnippetAtCursor(blankLine.source, blankLine.cursor, blankLine.cursor, sampleSuggestions[0]);
  assert.equal(
    blankResult.nextValue,
    '    async execute(_input, { fused }) {\n      await fused.call("stripe:createRefund", { /* params */ });\n      return { ok: true };\n    }',
  );
  assert.equal(selectedText(blankResult), "/* params */");

  // End of an existing statement inserts on the next line with matching indentation.
  const afterStmt = withCaret('      const status = "ready";|\n      return { ok: true };');
  const afterResult = insertFusedCallSnippetAtCursor(afterStmt.source, afterStmt.cursor, afterStmt.cursor, sampleSuggestions[1]);
  assert.equal(
    afterResult.nextValue,
    '      const status = "ready";\n      await fused.call("stripe:getInvoice", { /* params */ });\n      return { ok: true };',
  );
  assert.equal(selectedText(afterResult), "/* params */");

  // Expression assignment (`const invoice = |`) inserts inline without a trailing semicolon.
  const expr = withCaret("      const invoice = |");
  const exprResult = insertFusedCallSnippetAtCursor(expr.source, expr.cursor, expr.cursor, {
    ...sampleSuggestions[1],
    requiredParams: ["invoice"],
  });
  assert.equal(exprResult.nextValue, '      const invoice = await fused.call("stripe:getInvoice", { invoice: "" })');
  assert.equal(selectedText(exprResult), '""');
});

// Disambiguation emits clean bare slugs (`stripe`) when unambiguous and keeps scoped refs (`@acme/billing`) on collisions,
// while matching both bare (`stripe:`) and scoped (`@local/stripe:`) prefixes in planning and filtering.
test("assignCanonicalCallServiceSlugs disambiguates bare vs scoped slugs and preserves dual prefix matching", () => {
  const disambiguated = assignCanonicalCallServiceSlugs([
    { serviceId: "svc-stripe", serviceSlug: "@local/stripe", serviceName: "Stripe", canonicalRef: "@local/stripe", version: "2026-01" },
    { serviceId: "svc-acme", serviceSlug: "@acme/billing", serviceName: "Acme Billing", canonicalRef: "@acme/billing", version: "1.0.0" },
    { serviceId: "svc-partner", serviceSlug: "@partner/billing", serviceName: "Partner Billing", canonicalRef: "@partner/billing", version: "1.0.0" },
  ]);

  // Single `@local/stripe` resolves to clean bare `stripe`, while colliding billing targets stay provider-scoped.
  assert.deepEqual(
    disambiguated.map((item) => [item.serviceId, item.serviceSlug, item.canonicalRef]),
    [
      ["svc-stripe", "stripe", "@local/stripe"],
      ["svc-acme", "@acme/billing", "@acme/billing"],
      ["svc-partner", "@partner/billing", "@partner/billing"],
    ],
  );

  // Search planning matches BOTH `"stripe:"` and `"@local/stripe:"` to `@local/stripe`, and isolates scoped `"@acme/billing:"`.
  assert.deepEqual(
    planFusedCallSearchRequests(disambiguated, "stripe:").map((req) => req.service.serviceSlug),
    ["stripe"],
  );
  assert.deepEqual(
    planFusedCallSearchRequests(disambiguated, "@local/stripe:").map((req) => req.service.serviceSlug),
    ["stripe"],
  );
  assert.deepEqual(
    planFusedCallSearchRequests(disambiguated, "@acme/billing:").map((req) => req.service.serviceSlug),
    ["@acme/billing"],
  );
  assert.deepEqual(
    planFusedCallSearchRequests(disambiguated, "billing:").map((req) => req.service.serviceSlug),
    ["@acme/billing", "@partner/billing"],
  );
  assert.deepEqual(planFusedCallSearchRequests(disambiguated, "@other/stripe:"), []);

  const suggestions = [
    {
      callId: "stripe:GetWebhookEndpoints",
      serviceSlug: "stripe",
      serviceName: "Stripe",
      serviceRef: "@local/stripe",
      operationName: "GetWebhookEndpoints",
    },
    {
      callId: "@acme/billing:getInvoice",
      serviceSlug: "@acme/billing",
      serviceName: "Acme Billing",
      serviceRef: "@acme/billing",
      operationName: "getInvoice",
    },
    {
      callId: "@partner/billing:getInvoice",
      serviceSlug: "@partner/billing",
      serviceName: "Partner Billing",
      serviceRef: "@partner/billing",
      operationName: "getInvoice",
    },
  ];

  // Filtering supports both `"stripe:"` and `"@local/stripe:"` for unambiguous services.
  assert.deepEqual(
    filterFusedCallSuggestions(suggestions, "stripe:").map((item) => item.callId),
    ["stripe:GetWebhookEndpoints"],
  );
  assert.deepEqual(
    filterFusedCallSuggestions(suggestions, "@local/stripe:").map((item) => item.callId),
    ["stripe:GetWebhookEndpoints"],
  );
  assert.deepEqual(
    filterFusedCallSuggestions(suggestions, "@local/stripe:getweb").map((item) => item.callId),
    ["stripe:GetWebhookEndpoints"],
  );
  assert.deepEqual(filterFusedCallSuggestions(suggestions, "@other/stripe:"), []);

  // Ambiguous `"billing:"` surfaces both disambiguated scoped callIds, while `"@acme/billing:"` isolates Acme only.
  assert.deepEqual(
    filterFusedCallSuggestions(suggestions, "billing:").map((item) => item.callId),
    ["@acme/billing:getInvoice", "@partner/billing:getInvoice"],
  );
  assert.deepEqual(
    filterFusedCallSuggestions(suggestions, "@acme/billing:").map((item) => item.callId),
    ["@acme/billing:getInvoice"],
  );
});

// Surface-qualified MCP and A2A autocomplete formats `<slug>/mcp:<op>` and `<slug>/a2a:<action>`, filters cleanly, and resolves param contracts.
test("surface-qualified MCP and A2A autocomplete planning, filtering, formatting, and param resolution", () => {
  assert.deepEqual(formatFusedCallId("github-mcp", { name: "get_me", path: "/user" }), {
    callId: "github-mcp:get_me",
    surface: "",
  });
  assert.deepEqual(formatFusedCallId("github-mcp", { name: "get_me", path: "/mcp/tools/get_me" }), {
    callId: "github-mcp/mcp:get_me",
    surface: "mcp",
  });
  assert.deepEqual(formatFusedCallId("dispute-agent", { name: "sendMessage", path: "/message:send" }), {
    callId: "dispute-agent/a2a:sendMessage",
    surface: "a2a",
  });

  const multiServices = [
    { serviceId: "svc-gh", serviceSlug: "github-mcp", serviceName: "GitHub MCP", canonicalRef: "@local/github-mcp", version: "1.0.0" },
    { serviceId: "svc-a2a", serviceSlug: "dispute-agent", serviceName: "Dispute Agent", canonicalRef: "@local/dispute-agent", version: "1.0.0" },
  ];
  assert.deepEqual(
    planFusedCallSearchRequests(multiServices, "github-mcp/mcp:get").map((r) => [r.service.serviceSlug, r.q]),
    [["github-mcp", "get"]],
  );
  assert.deepEqual(
    planFusedCallSearchRequests(multiServices, "@local/github-mcp/mcp:").map((r) => [r.service.serviceSlug, r.q]),
    [["github-mcp", ""]],
  );
  assert.deepEqual(
    planFusedCallSearchRequests(multiServices, "dispute-agent/a2a:send").map((r) => [r.service.serviceSlug, r.q]),
    [["dispute-agent", "send"]],
  );

  const multiSuggestions = [
    { callId: "github-mcp:get_me", serviceSlug: "github-mcp", surface: "", serviceRef: "@local/github-mcp", operationName: "get_me", method: "GET", path: "/user" },
    { callId: "github-mcp/mcp:get_me", serviceSlug: "github-mcp", surface: "mcp", serviceRef: "@local/github-mcp", operationName: "get_me", method: "MCP", path: "/mcp/tools/get_me" },
    { callId: "github-mcp/mcp:search_repositories", serviceSlug: "github-mcp", surface: "mcp", serviceRef: "@local/github-mcp", operationName: "search_repositories", method: "MCP", path: "/mcp/tools/search_repositories" },
    { callId: "dispute-agent/a2a:sendMessage", serviceSlug: "dispute-agent", surface: "a2a", serviceRef: "@local/dispute-agent", operationName: "sendMessage", method: "A2A", path: "/message:send" },
  ];

  // Unqualified `"github-mcp:"` shows both REST and MCP surfaces; `"github-mcp/mcp:"` isolates strictly to MCP.
  assert.equal(filterFusedCallSuggestions(multiSuggestions, "github-mcp:").length, 3);
  assert.deepEqual(
    filterFusedCallSuggestions(multiSuggestions, "github-mcp/mcp:").map((item) => item.callId),
    ["github-mcp/mcp:get_me", "github-mcp/mcp:search_repositories"],
  );
  assert.deepEqual(
    filterFusedCallSuggestions(multiSuggestions, "@local/github-mcp/mcp:get").map((item) => item.callId),
    ["github-mcp/mcp:get_me"],
  );
  assert.deepEqual(
    filterFusedCallSuggestions(multiSuggestions, "dispute-agent/a2a:").map((item) => item.callId),
    ["dispute-agent/a2a:sendMessage"],
  );

  // Parameter contract lookup strips `/mcp` and `/a2a` cleanly to locate the base workspace service.
  assert.deepEqual(splitCallIdTarget("github-mcp/mcp:get_me"), { serviceToken: "github-mcp", operationName: "get_me" });
  assert.equal(resolveCallOperationTarget("github-mcp/mcp:get_me", multiServices)?.serviceId, "svc-gh");
  assert.equal(resolveCallOperationTarget("dispute-agent/a2a:sendMessage", multiServices)?.serviceId, "svc-a2a");
});
