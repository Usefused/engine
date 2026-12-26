import { describe, expect, it } from "vitest";
import { Fixture as RuntimeFixture, FixtureOperation, FixtureSchemaContract } from "./fixture.js";
import { SEARCH_DOCS_MAX_BYTES, SEARCH_DOCS_MAX_LIMIT, searchDocs } from "./searchDocs.js";

const testServer = {
  name: "search-docs-test", title: "Search docs test", version: "1.0.0",
  description: "Exercise operation documentation search.",
} as const;

class Fixture extends RuntimeFixture {
  /** Supplies complete server identity while individual tests focus on catalogue behavior. */
  constructor(
    operations: FixtureOperation[],
    schemaDefinitions: Record<string, Record<string, FixtureSchemaContract>> = {},
  ) {
    super(operations, schemaDefinitions, testServer);
  }
}

const listRepos: FixtureOperation = {
  operation_id: "github.listRepos",
  service_id: "svc-1",
  name: "List user repositories",
  description: "List public repositories for a GitHub user.",
  method: "GET",
  path: "/users/{username}/repos",
  pagination: { supported: true, caller_bound_supported: true, engine_max_pages: 100 },
  parameters: [{
    name: "username", in: "path", required: true, type: "string", description: "",
    serialization: { style: "simple", explode: false, allow_reserved: false, allow_empty_value: false },
  }],
  responses: { "200": { description: "Repositories", representations: [] } },
};

const getRepo: FixtureOperation = {
  operation_id: "github.getRepo",
  service_id: "svc-1",
  name: "Get a repository",
  description: "Get one repository by owner and name.",
  method: "GET",
  path: "/repos/{owner}/{repo}",
  pagination: { supported: false, caller_bound_supported: false },
  parameters: ["owner", "repo"].map((name) => ({
    name, in: "path" as const, required: true, type: "string", description: "",
    serialization: { style: "simple", explode: false, allow_reserved: false, allow_empty_value: false },
  })),
  request_content: {
    required: true,
    payload_parameter: "body",
    representations: [{ media_type: "application/json", serialization: "json" }],
  },
  responses: {
    "200": {
      description: "Repository",
      representations: [{
        media_type: "application/json",
        schema: {
          dialect: "https://json-schema.org/draft/2020-12/schema",
          raw: { type: "object", properties: { id: { type: "string" } } },
          content_hash: "sha256:test",
          projection: { type: "object", properties: { id: { type: "string" } } },
        },
      }],
    },
  },
};

const insertCalendarEvent: FixtureOperation = {
  operation_id: "calendar.events.insert",
  service_id: "svc-calendar",
  name: "Insert calendar event",
  description: "Create an event on a calendar.",
  method: "POST",
  path: "/calendars/{calendarId}/events",
  pagination: { supported: false, caller_bound_supported: false },
  parameters: [{
    name: "calendarId", in: "path", required: true, type: "string", description: "Calendar identifier.",
    serialization: { style: "simple", explode: false, allow_reserved: false, allow_empty_value: false },
  }],
  request_content: {
    required: true,
    representations: [{
      media_type: "application/json",
      serialization: "json",
      schema: {
        dialect: "https://json-schema.org/draft/2020-12/schema",
        raw: {
          type: "object",
          properties: {
            summary: { type: "string" },
            start: { type: "object" },
            end: { type: "object" },
          },
          required: ["start", "end"],
          additionalProperties: false,
        },
        content_hash: "sha256:calendar-event",
        projection: {
          type: "object",
          properties: {
            summary: { type: "string" },
            start: { type: "object" },
            end: { type: "object" },
          },
          required: ["start", "end"],
        },
      },
    }],
  },
  responses: { "200": { description: "Created event", representations: [] } },
};

/** testFixture returns one deterministic mixed physical catalogue. */
function testFixture(): Fixture {
  return new Fixture([listRepos, getRepo]);
}

/** encodedBytes measures the exact UTF-8 tool-result cost asserted by the runtime. */
function encodedBytes(value: unknown): number {
  return Buffer.byteLength(JSON.stringify(value), "utf8");
}

/** oversizedResponseOperation creates a valid section that cannot fit the semantic output budget. */
function oversizedResponseOperation(): FixtureOperation {
  return {
    ...getRepo,
    operation_id: "github.largeRepo",
    name: "Get a large repository contract",
    responses: {
      "200": {
        description: "Large schema",
        representations: [{
          media_type: "application/json",
          schema: {
            dialect: "https://json-schema.org/draft/2020-12/schema",
            raw: { type: "object", description: "x".repeat(SEARCH_DOCS_MAX_BYTES * 2) },
            content_hash: "sha256:large",
            projection: { type: "object" },
          },
        }],
      },
    },
  };
}

/** largeProperties creates navigable schema data that exceeds the semantic budget as a whole. */
function largeProperties(count: number): Record<string, { description: string }> {
  const properties: Record<string, { description: string }> = {};
  for (let index = 0; index < count; index++) {
    properties[`field_${String(index).padStart(4, "0")}`] = { description: "é".repeat(48) };
  }
  return properties;
}

/** largeSchemaProperties creates a flat request projection that cannot fit in one documentation result. */
function largeSchemaProperties(count: number): Record<string, { type: string }> {
  const properties: Record<string, { type: string }> = {};
  for (let index = 0; index < count; index++) {
    properties[`request_field_${String(index).padStart(5, "0")}`] = { type: "string" };
  }
  return properties;
}

describe("searchDocs", () => {
  // Orientation must not spend its budget on unusable partial schemas.
  it("returns a bounded schema-free list window", () => {
    const result = searchDocs(testFixture(), {});
    // Narrowing fails explicitly when routing regresses so later schema-free assertions remain meaningful.
    if (result.mode !== "list") throw new Error("expected list mode");

    expect(result.operations).toHaveLength(2);
    expect(result.total).toBe(2);
    expect(result.truncated).toBe(false);
    for (const operation of result.operations) {
      // List mode never spends its semantic budget on partial schema fragments.
      expect(operation).not.toHaveProperty("parameters");
      expect(operation).not.toHaveProperty("responses");
      expect(operation).not.toHaveProperty("pagination");
    }
    expect(encodedBytes(result)).toBeLessThanOrEqual(SEARCH_DOCS_MAX_BYTES);
  });

  // One bounded ranking replaces a catalogue scan followed by a mandatory exact lookup.
  it("ranks intent and clamps the result window", () => {
    const result = searchDocs(testFixture(), { query: "list repositories", limit: SEARCH_DOCS_MAX_LIMIT + 20 });
    // Query assertions require the ranked branch rather than a silently changed mode.
    if (result.mode !== "query") throw new Error("expected query mode");

    expect(result.operations[0]?.operation_id).toBe("github.listRepos");
    expect(result.operations.length).toBeLessThanOrEqual(SEARCH_DOCS_MAX_LIMIT);
    expect(encodedBytes(result)).toBeLessThanOrEqual(SEARCH_DOCS_MAX_BYTES);
  });

  // Small reviewed input contracts remain directly usable while full response documentation is retrieved only when needed.
  it("returns a ready call schema without duplicate raw documentation", () => {
    const result = searchDocs(testFixture(), { operationId: "github.getRepo" });
    // Physical detail is required before inspecting its parameter and response contract.
    if (result.mode !== "operationId" || "error" in result || !("params_schema" in result.operation)) {
      throw new Error("expected physical operation detail");
    }

    expect(result.operation.params_schema?.required).toEqual(["body", "owner", "repo"]);
    expect(result.operation).not.toHaveProperty("parameters");
    expect(result.operation.pagination).toEqual({
      supported: false,
      caller_bound_supported: false,
      usage: "One provider request. Omit pagination options. Manual paging requires documented page input, continuation and stop condition; never infer them from names.",
    });
    expect(result.operation).not.toHaveProperty("responses");
    // Full response contracts remain retrievable without duplication in every exact lookup.
    const response = searchDocs(testFixture(), { operationId: "github.getRepo", section: "response:200" });
    expect(response).toMatchObject({ mode: "section", value: getRepo.responses?.["200"] });
    expect(result.operation.execution_ready).toBe(true);
    expect(result.operation).not.toHaveProperty("next_action");
    expect(result.operation.schema_status).toEqual({
      complete: false,
      included_sections: ["params_schema"],
      available_sections: ["params_schema", "parameters", "request", "response:200"],
    });
  });

  // Agents should not need to infer the flat call convention from separate path and body documents.
  it("returns one canonical flattened params schema for a physical operation", () => {
    const result = searchDocs(new Fixture([insertCalendarEvent]), { query: "create calendar event" });
    // The ranked operation must be narrowed before asserting its physical call contract.
    if (result.mode !== "query" || !("params_schema" in result.operations[0])) {
      throw new Error("expected ranked physical params schema");
    }

    expect(result.operations[0].execution_ready).toBe(true);
    expect(result.operations[0]).not.toHaveProperty("next_action");
    expect(result.operations[0].params_schema).toEqual({
      type: "object",
      description: "Pass endpoint parameters and request-body fields together in this single flat params object.",
      properties: {
        calendarId: { type: "string", description: "Calendar identifier." },
        summary: { type: "string" },
        start: { type: "object" },
        end: { type: "object" },
      },
      required: ["calendarId", "end", "start"],
      additionalProperties: false,
    });
    expect(result.operations[0].params_schema?.properties).not.toHaveProperty("body");
    expect(result.operations[0].schema_status).toEqual({
      complete: false,
      included_sections: ["params_schema"],
      available_sections: ["params_schema", "parameters", "request", "response:200"],
    });
    expect(result.operations[0]).not.toHaveProperty("parameters");
    expect(result.operations[0]).not.toHaveProperty("request_content");
    expect(result.operations[0]).not.toHaveProperty("responses");
  });

  // Pagination-looking provider parameters cannot manufacture an absent Engine contract.
  it("does not infer pagination from GET parameter names", () => {
    const operation: FixtureOperation = {
      ...getRepo,
      operation_id: "github.getRepoPage",
      parameters: [...(getRepo.parameters ?? []), {
        name: "cursor", in: "query", required: false, type: "string", description: "",
        serialization: { style: "form", explode: true, allow_reserved: false, allow_empty_value: false },
      }],
    };
    const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
    // Exact detail proves the documented provider input cannot change Engine-owned policy metadata.
    if (result.mode !== "operationId" || "error" in result || !("pagination" in result.operation)) {
      throw new Error("expected physical operation detail");
    }

    expect(result.operation.pagination).toMatchObject({ supported: false, caller_bound_supported: false });
    expect(result.operation.pagination.usage).toContain("never infer them from names");
  });

  // Non-GET operations need the omission rule without irrelevant manual GET instructions.
  it("keeps unsupported POST guidance method-appropriate", () => {
    const operation: FixtureOperation = { ...getRepo, operation_id: "github.createRepo", method: "POST" };
    const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
    // Exact detail is required before comparing the method-specific instruction.
    if (result.mode !== "operationId" || "error" in result || !("pagination" in result.operation)) {
      throw new Error("expected physical operation detail");
    }

    expect(result.operation.pagination.usage).toBe("One provider request. Omit pagination options.");
  });

  // Paginated list guidance must show the separate execution control rather than provider page-size fields.
  it("explains how to bound Engine traversal for a paginated physical operation", () => {
    const result = searchDocs(testFixture(), { operationId: "github.listRepos" });
    // Exact physical detail is required before asserting its execution guidance.
    if (result.mode !== "operationId" || "error" in result || !("pagination" in result.operation)) {
      throw new Error("expected physical operation detail");
    }

    expect(result.operation.pagination).toEqual({
      supported: true,
      caller_bound_supported: true,
      engine_max_pages: 100,
      usage: "Engine paginates automatically. For partial results, use script: call(operationId, params, {pagination:{maxPages:N}}), where 0 < N < engine_max_pages for this operation only.",
    });
    // Discovery must not leak provider continuation internals through the public policy summary.
    for (const privatePolicyField of ["request", "response", "continuation", "termination"]) {
      // Discovery exposes only agent-owned controls, never provider continuation internals.
      expect(result.operation.pagination).not.toHaveProperty(privatePolicyField);
    }
  });

  // Ranked results may identify pagination support but cannot expose a reusable caller bound from a neighboring operation.
  it("requires exact lookup for boundable operations in mixed GET query results", () => {
    const result = searchDocs(testFixture(), { query: "repositories", limit: 2 });
    // Guidance assertions require ranked physical detail rather than schema-free list mode.
    if (result.mode !== "query") throw new Error("expected query mode");

    const guidance = Object.fromEntries(result.operations.map((operation) => [operation.operation_id, "pagination" in operation ? operation.pagination : undefined]));
    expect(guidance["github.listRepos"]).toMatchObject({ supported: true, exact_lookup_required: true });
    expect(guidance["github.listRepos"]).not.toHaveProperty("caller_bound_supported");
    expect(guidance["github.listRepos"]).not.toHaveProperty("engine_max_pages");
    expect(guidance["github.getRepo"]).toMatchObject({ supported: false });
    expect(guidance["github.getRepo"]).not.toHaveProperty("caller_bound_supported");
    expect(guidance["github.listRepos"]?.usage).toContain("exact operationId detail");
    expect(guidance["github.listRepos"]?.usage).toContain("Execute now without options");
    expect(guidance["github.listRepos"]?.usage).toContain("only to request a lower page bound");
    expect(guidance["github.listRepos"]?.usage).not.toMatch(/third|maxPages|engine_max_pages|\{\s*pagination/i);
    expect(guidance["github.getRepo"]?.usage).toContain("Omit pagination options");
  });

  // A one-page policy is automatic but cannot accept the strict lower bound used by caller controls.
  it("tells callers to omit pagination when the Engine limit is one page", () => {
    const operation: FixtureOperation = {
      ...listRepos,
      operation_id: "github.onePageRepos",
      pagination: { supported: true, caller_bound_supported: false, engine_max_pages: 1 },
    };
    const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
    // Exact physical detail is required before asserting the one-page policy instruction.
    if (result.mode !== "operationId" || "error" in result || !("pagination" in result.operation)) {
      throw new Error("expected physical operation detail");
    }

    expect(result.operation.pagination).toEqual({
      supported: true,
      caller_bound_supported: false,
      engine_max_pages: 1,
      usage: "Engine paginates automatically. Omit pagination options; no lower positive bound is available.",
    });
  });

  // Ranked supported operations share one exact-lookup boundary even when exact detail ultimately exposes no caller bound.
  it("withholds one-page caller policy from query mode", () => {
    const operation: FixtureOperation = {
      ...listRepos,
      operation_id: "github.onePageRepos",
      pagination: { supported: true, caller_bound_supported: false, engine_max_pages: 1 },
    };
    const result = searchDocs(new Fixture([operation]), { query: "one page repositories" });
    // Query mode must be inspected separately from the exact one-page assertion above.
    if (result.mode !== "query" || !("pagination" in result.operations[0])) {
      throw new Error("expected ranked physical operation detail");
    }

    expect(result.operations[0].pagination).toMatchObject({ supported: true, exact_lookup_required: true });
    expect(result.operations[0].pagination).not.toHaveProperty("caller_bound_supported");
    expect(result.operations[0].pagination).not.toHaveProperty("engine_max_pages");
  });

  // Oversized schemas must remain absent as a whole instead of masquerading as complete detail.
  it("omits an oversized section whole and advertises lazy recovery", () => {
    const fixture = new Fixture([oversizedResponseOperation()]);
    const result = searchDocs(fixture, { operationId: "github.largeRepo" });
    // Exact detail must survive even when one section cannot be admitted.
    if (result.mode !== "operationId" || "error" in result || !("schema_status" in result.operation)) {
      throw new Error("expected bounded operation detail");
    }

    expect(result.operation.schema_status.complete).toBe(false);
    expect(result.operation.schema_status.available_sections).toContain("response:200");
    expect(result.operation.schema_status.included_sections).not.toContain("response:200");
    expect(result.operation).not.toHaveProperty("responses");
    expect(result.operation.execution_ready).toBe(true);
    expect(result.operation).not.toHaveProperty("next_action");
    expect(encodedBytes(result)).toBeLessThanOrEqual(SEARCH_DOCS_MAX_BYTES);
  });

  // An omitted call schema needs one machine-readable discovery action before execute.
  it("marks an oversized physical call schema not ready and supplies its exact next action", () => {
    const properties = largeSchemaProperties(3_000);
    const operation: FixtureOperation = {
      ...insertCalendarEvent,
      operation_id: "calendar.events.largeInsert",
      request_content: {
        required: true,
        representations: [{
          media_type: "application/json",
          serialization: "json",
          schema: {
            dialect: "https://json-schema.org/draft/2020-12/schema",
            raw: { type: "object", properties },
            content_hash: "sha256:large-calendar-event",
            projection: { type: "object", properties },
          },
        }],
      },
    };
    const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
    // Exact metadata must remain usable even when its canonical parameter section needs lazy retrieval.
    if (result.mode !== "operationId" || "error" in result) {
      throw new Error("expected bounded physical operation detail");
    }

    expect(result.operation.execution_ready).toBe(false);
    expect(result.operation).not.toHaveProperty("params_schema");
    expect(result.operation.next_action).toEqual({
      tool: "search_docs",
      arguments: { operationId: "calendar.events.largeInsert", section: "params_schema" },
    });
    expect(encodedBytes(result)).toBeLessThanOrEqual(SEARCH_DOCS_MAX_BYTES);
  });

  // Lazy retrieval returns the selected reviewed subtree without projection or rewriting.
  it("retrieves an exact JSON Pointer subtree from an advertised section", () => {
    const result = searchDocs(testFixture(), {
      operationId: "github.getRepo",
      section: "response:200",
      schemaPath: "/representations/0/schema/raw/properties/id",
    });
    // A section routing or validation failure must not be mistaken for an absent schema value.
    if (result.mode !== "section" || "error" in result) throw new Error("expected section result");

    expect(result.value).toEqual({ type: "string" });
    expect(result.schema_status.complete).toBe(true);
    expect(result.schema_path).toBe("/representations/0/schema/raw/properties/id");
  });

  // Oversized roots need exact navigation hints rather than silently shortened schema values.
  it("returns deterministic child pointers instead of a partial oversized value", () => {
    const result = searchDocs(new Fixture([oversizedResponseOperation()]), {
      operationId: "github.largeRepo",
      section: "response:200",
    });
    // The recovery path is a successful incomplete result, not an opaque size error.
    if (result.mode !== "section" || "error" in result) throw new Error("expected bounded section result");

    expect(result.schema_status.complete).toBe(false);
    expect(result).not.toHaveProperty("value");
    expect(result.available_schema_paths).toEqual(["/description", "/representations"]);
    expect(encodedBytes(result)).toBeLessThanOrEqual(SEARCH_DOCS_MAX_BYTES);
  });

  // Invalid selectors must not trigger broader discovery or expose fixture data in an error.
  it("rejects invalid or unknown exact requests with stable errors", () => {
    const missing = searchDocs(testFixture(), { operationId: "private.operation" });
    expect(missing).toEqual({ mode: "operationId", error: "no such operationId" });
    const invalidPointer = searchDocs(testFixture(), {
      operationId: "github.getRepo", section: "response:200", schemaPath: "not-absolute",
    });
    expect(invalidPointer).toEqual({ mode: "section", error: "schemaPath must be an RFC 6901 JSON Pointer" });
  });

  // Prose has an explicit loss marker; schemas never use the same shortening path.
  it("truncates only prose and marks that intentional change", () => {
    const operation = { ...listRepos, operation_id: "long.description", description: "é".repeat(600) };
    const result = searchDocs(new Fixture([operation]), {});
    // Prose bounds are asserted on the schema-free orientation branch.
    if (result.mode !== "list") throw new Error("expected list mode");

    expect(result.operations[0].description_truncated).toBe(true);
    expect(Buffer.byteLength(result.operations[0].description, "utf8")).toBeLessThanOrEqual(512);
  });

  // Equal lexical evidence must not depend on fixture insertion order.
  it("uses query default three, maximum five, and deterministic ties", () => {
    const physical = Array.from({ length: 6 }, (_, index) => ({
      ...listRepos,
      operation_id: `shared.physical${index}`,
      name: "Repository workflow",
      description: "Shared repository workflow",
    }));
    const fixture = new Fixture(physical);
    const defaulted = searchDocs(fixture, { query: "shared" });
    const clamped = searchDocs(fixture, { query: "shared", limit: 100 });
    // Both windows use the same ranking and stable operation IDs.
    if (defaulted.mode !== "query" || clamped.mode !== "query") throw new Error("expected query mode");
    expect(defaulted.operations).toHaveLength(3);
    expect(clamped.operations).toHaveLength(5);
    expect(defaulted.operations.map(({ operation_id }) => operation_id)).toEqual([
      "shared.physical0", "shared.physical1", "shared.physical2",
    ]);
    expect(JSON.stringify(defaulted)).not.toContain("score");
  });

  // Whitespace has no intent evidence and therefore cannot rank every operation as a match.
  it("treats whitespace as list mode and keeps its summaries token-light", () => {
    const result = searchDocs(testFixture(), { query: " \n\t " });

    // The routing invariant distinguishes orientation from a ranked callable response.
    if (result.mode !== "list") throw new Error("expected list mode");
    expect(result).toMatchObject({ total: 2, truncated: false });
    expect(result.operations[0]).not.toHaveProperty("path");
    expect(result.operations[0]).not.toHaveProperty("schema_status");
  });

  // Request contracts take priority because callers need them to construct a valid execution.
  it("packs request data before a response that cannot then fit", () => {
    const operation = {
      ...getRepo,
      operation_id: "github.requestFirst",
      request_content: {
        required: true,
        representations: [{ media_type: "application/json", serialization: "json" as const, example: "r".repeat(45_000) }],
      },
      responses: { "200": { description: "s".repeat(30_000), representations: [] } },
    };
    const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
    // Budget pressure still produces exact detail with explicit section completeness.
    if (result.mode !== "operationId" || "error" in result) throw new Error("expected exact detail");

    expect(result.operation.schema_status.included_sections).toEqual(["params_schema"]);
    expect(result.operation.schema_status.included_sections).not.toContain("response:200");
    expect(result.operation.schema_status.complete).toBe(false);
  });

  // Pointer validation stays deterministic and bounded across malformed and absent paths.
  it("rejects malformed, missing, and over-deep schema paths", () => {
    const fixture = testFixture();
    const paths = ["relative", "/bad~2escape", "/missing", "/x".repeat(33)];
    for (const schemaPath of paths) {
      const result = searchDocs(fixture, { operationId: "github.getRepo", section: "response:200", schemaPath });
      expect(result).toHaveProperty("error");
    }
  });


});

// Classifier-selected results retain query-mode safety instead of masquerading as exact lookup.
it("packs classified operation names as query results and preserves abstention", () => {
  const fixture = new Fixture([listRepos, getRepo]);
  const selected = searchDocs(fixture, { query: "intent without lexical overlap" }, ["github.listRepos"]);
  expect(selected.mode).toBe("query");
  // Query results must never acquire exact-only pagination authorization from semantic selection.
  if (selected.mode !== "query") throw new Error("expected query result");
  expect(selected.operations[0].operation_id).toBe("github.listRepos");
  expect(selected.operations[0]).toMatchObject({ pagination: { exact_lookup_required: true } });
  expect(selected.operations[0]).not.toHaveProperty("pagination.caller_bound_supported");
  expect(searchDocs(fixture, { query: "intent" }, [])).toMatchObject({ mode: "query", operations: [], total: 0 });
  expect(searchDocs(fixture, { query: "intent", operationId: "github.getRepo" }, ["github.listRepos"])).toMatchObject({ mode: "operationId", operation: { operation_id: "github.getRepo" } });
});

// Response summaries must stay bounded and cannot guess one shape across different success responses.
it("omits ambiguous response summaries and bounds advertised field names", () => {
  const ambiguous = { ...getRepo, responses: { ...getRepo.responses, "201": getRepo.responses!["200"] } };
  const result = searchDocs(new Fixture([ambiguous]), { operationId: ambiguous.operation_id });
  expect(result).not.toHaveProperty("operation.response_summary.type");
  const fields = Object.fromEntries(Array.from({ length: 50 }, (_, index) => [`field${index}`, { type: "string" }]));
  const bounded = { ...getRepo, responses: { "200": { description: "Response", representations: [{ media_type: "application/json", schema: {
    dialect: "https://json-schema.org/draft/2020-12/schema", raw: { type: "object", properties: fields }, content_hash: "synthetic", projection: { type: "object" },
  } }] } } };
  const summary = searchDocs(new Fixture([bounded]), { operationId: bounded.operation_id });
  expect(summary).toMatchObject({ operation: { response_summary: { type: "object", fields_truncated: true } } });
  // Narrow the public union before checking the bounded summary collection.
  if (summary.mode !== "operationId" || "error" in summary) throw new Error("expected exact operation");
  expect(summary.operation.response_summary?.fields).toHaveLength(12);
});

// Imported schemas may contain constraints beyond the canonical flat shape, so empty examples must not bypass them.
it("does not invent an empty executable example for a constrained imported schema", () => {
  const operation: FixtureOperation = { ...getRepo, imported_input_schema: { type: "object", properties: {}, required: [], additionalProperties: false, minProperties: 1 } };
  const result = searchDocs(new Fixture([operation]), { operationId: operation.operation_id });
  expect(result).not.toHaveProperty("operation.execute_example");
});

// Unified App function exports carry authored input/output schemas without HTTP method, path, or pagination.
it("renders kind=function exports cleanly without HTTP method or path", () => {
  const fnOp: FixtureOperation = {
    kind: "function",
    operation_id: "orders.summarize",
    service_id: "",
    name: "orders.summarize",
    description: "Summarize recent orders.",
    input_schema: { type: "object", properties: { limit: { type: "integer" } }, required: ["limit"], additionalProperties: false },
    output_schema: { type: "object", properties: { total: { type: "number" } }, required: ["total"], additionalProperties: false },
    pagination: { supported: false, caller_bound_supported: false },
  };
  const fnFixture = new Fixture([fnOp]);
  const list = searchDocs(fnFixture, {});
  // Narrow explicitly so a mode regression fails instead of silently skipping assertions.
  if (list.mode !== "list") throw new Error(`expected list mode, got ${list.mode}`);
  expect(list.operations[0].kind).toBe("function");
  expect(list.operations[0].method).toBeUndefined();
  const detail = searchDocs(fnFixture, { operationId: "orders.summarize" });
  // Narrow explicitly so unexpected error or mode regressions fail loudly.
  if (detail.mode !== "operationId" || "error" in detail) throw new Error(`expected exact operationId detail, got ${JSON.stringify(detail)}`);
  expect(detail.operation.kind).toBe("function");
  expect(detail.operation.method).toBeUndefined();
  expect(detail.operation.path).toBeUndefined();
  expect(detail.operation.execution_ready).toBe(true);
  expect(detail.operation.pagination).toMatchObject({ supported: false, caller_bound_supported: false });
  expect(detail.operation.schema_status.available_sections).toEqual(["params_schema", "output_schema"]);
  const output = searchDocs(fnFixture, { operationId: "orders.summarize", section: "output_schema" });
  expect(output).toMatchObject({ mode: "section", value: fnOp.output_schema });
});
