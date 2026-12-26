import assert from "node:assert/strict";
import fs from "node:fs";
import path from "node:path";
import test, { describe } from "node:test";
import {
  MANIFEST_V2_MAX_BYTES,
  ManifestV2ValidationError,
  canonicalJsonV1,
  manifestV2Digest,
  parseManifestV2Json,
  validateManifestV2,
  type ManifestV2,
} from "../src/manifest_v2";

const fixturesDir = path.resolve(__dirname, "../../../contract-fixtures/execution/app-v2");

interface FixtureItem {
  file: string;
  outcome: string;
  canonical_digest?: string;
}

interface FixtureInventory {
  manifest_version: number;
  fixtures: FixtureItem[];
}

// Build a minimal valid Manifest v2 object so standalone tests run without external fixtures.
function minimalManifest(): ManifestV2 {
  return {
    schemaVersion: 2,
    app: {
      name: "inline-app",
      version: "1.0.0",
      sourceSetDigest: `sha256:${"1".repeat(64)}`,
      compilerRevision: "compiler-v2.0.0",
    },
    services: [
      {
        localId: "svc_main",
        serviceKey: "fixture/main",
        serviceId: "11111111-1111-4111-8111-000000000101",
        serviceVersionId: "11111111-1111-4111-8111-000000000201",
        contractDigest: `sha256:${"a".repeat(64)}`,
      },
    ],
    operations: [
      {
        id: "op_get",
        serviceLocalId: "svc_main",
        service: "fixture/main",
        operation: "getItem",
        stableKey: "fixture/main:getItem",
        serviceId: "11111111-1111-4111-8111-000000000101",
        serviceVersionId: "11111111-1111-4111-8111-000000000201",
        endpointId: "11111111-1111-4111-8111-000000000301",
        protocol: "http",
        contractDigest: `sha256:${"b".repeat(64)}`,
      },
    ],
    apps: [],
    entries: [
      {
        id: "entry_get",
        kind: "function",
        handlerId: "h_get",
        inputSchema: { type: "object" },
        outputSchema: { type: "object" },
        idempotency: "on",
        directOperationIds: ["op_get"],
        transitiveOperationIds: ["op_get"],
        calledAppExports: [],
        approvedEntryCalls: [],
        sourceSpan: { file: "src/app.ts", line: 1, column: 1 },
      },
    ],
    exports: { "items.get": "entry_get" },
    triggers: [],
    lifecycle: [],
    delivery: { rest: true, publicContractDigest: `sha256:${"2".repeat(64)}` },
  };
}

// Assert that validateManifestV2 throws the exact expected stable contract error code.
function expectErrorCode(value: unknown, code: string): void {
  assert.throws(
    () => validateManifestV2(value),
    (err: unknown) => err instanceof ManifestV2ValidationError && err.code === code,
    `expected ManifestV2ValidationError(${code})`,
  );
}

// Assert that parseManifestV2Json throws the exact expected stable contract error code.
function expectParseErrorCode(raw: string | Uint8Array, code: string): void {
  assert.throws(
    () => parseManifestV2Json(raw),
    (err: unknown) => err instanceof ManifestV2ValidationError && err.code === code,
    `expected ManifestV2ValidationError(${code})`,
  );
}

// Standalone tests execute in both Registry and vendored Engine repositories.
describe("manifest v2 standalone", () => {
  // Confirm canonicalJsonV1 matches fused-canonical-json-v1 sorting, escaping, and number rules.
  test("canonicalJsonV1 normalizes keys, escapes, unicode, and numbers", () => {
    const out = canonicalJsonV1({
      z: -0,
      a: "<>&\u2028\u2029",
      é: "café",
      arr: [1.0, 12, 1000, -0.00123],
      "𐀀": 1,
      "": 2,
    });
    assert.equal(
      out,
      '{"a":"\\u003c\\u003e\\u0026\\u2028\\u2029","arr":[1,1.2e1,1e3,-1.23e-3],"z":0,"é":"café","":2,"𐀀":1}',
    );
  });

  // Ensure canonicalJsonV1 enforces nesting depth and rejects lone surrogates.
  test("canonicalJsonV1 enforces depth bound and rejects lone surrogates", () => {
    let deep: unknown = 0;
    for (let i = 0; i < 65; i++) deep = [deep];
    assert.throws(() => canonicalJsonV1(deep), ManifestV2ValidationError);
    assert.throws(() => canonicalJsonV1("\ud800"), ManifestV2ValidationError);
  });

  // Verify core invariants and digest stability even when external fixtures are absent.
  test("validateManifestV2 accepts minimal manifest and rejects invalid mutations", () => {
    const base = minimalManifest();
    assert.equal(validateManifestV2(base).schemaVersion, 2);
    assert.match(manifestV2Digest(base), /^sha256:[0-9a-f]{64}$/);

    const wrongVer = { ...base, schemaVersion: 1 };
    expectErrorCode(wrongVer, "unsupported_schema_version");

    const extraField = { ...base, bonus: true };
    expectErrorCode(extraField, "unknown_field");

    const protoExport = { ...base, exports: JSON.parse('{"a.__proto__":"entry_get"}') };
    expectErrorCode(protoExport, "prototype_export_key");

    const snapNoRec = { ...base, entries: [{ ...base.entries[0], snapshot: true }] };
    expectErrorCode(snapNoRec, "snapshot_without_recovery");

    const protectedHdr = {
      ...base,
      services: [{ ...base.services[0], defaultHeaders: { Host: "example.invalid" } }],
    };
    expectErrorCode(protectedHdr, "protected_default_header");
  });

  // Verify parseManifestV2Json enforces size ceiling, trailing tokens, duplicate keys, UTF-8, and literal schemaVersion.
  test("parseManifestV2Json enforces raw wire guards matching Go", () => {
    const validRaw = JSON.stringify(minimalManifest());
    assert.equal(parseManifestV2Json(validRaw).schemaVersion, 2);
    assert.equal(parseManifestV2Json(new TextEncoder().encode(validRaw)).schemaVersion, 2);

    expectParseErrorCode(" ".repeat(MANIFEST_V2_MAX_BYTES + 1), "manifest_too_large");
    expectParseErrorCode(new Uint8Array(MANIFEST_V2_MAX_BYTES + 1).fill(0x20), "manifest_too_large");
    expectParseErrorCode(`${validRaw} {}`, "invalid_json");
    expectParseErrorCode('{"schemaVersion":2,"schemaVersion":2}', "invalid_json");
    expectParseErrorCode('{"schemaVersion":2,"a":{"x":1,"\\u0078":2}}', "invalid_json");
    expectParseErrorCode(validRaw.replace('"schemaVersion":2', '"schemaVersion":2.0'), "unsupported_schema_version");
    expectParseErrorCode(validRaw.replace('"schemaVersion":2', '"schemaVersion":2e0'), "unsupported_schema_version");
    expectParseErrorCode(validRaw.replace('"schemaVersion":2', '"schemaVersion":"2"'), "unsupported_schema_version");
    expectParseErrorCode("[]", "invalid_json");
    expectParseErrorCode(new Uint8Array([0xff, 0xfe]), "invalid_json");
    expectParseErrorCode("\ud800", "invalid_json");
  });

  // Verify optional structured/string fields reject explicit null, blank strings, and explicit undefined.
  test("validateManifestV2 validates optional fields, explicit null, undefined, and empty descriptions", () => {
    const base = minimalManifest();
    const withEmptyDesc = {
      ...base,
      entries: [{ ...base.entries[0], description: "" }],
      delivery: { ...base.delivery, mcp: { enabled: true, description: "" } },
    };
    assert.equal(validateManifestV2(withEmptyDesc).schemaVersion, 2);

    expectErrorCode({ ...base, app: { ...base.app, ownerRef: undefined } }, "invalid_field");
    expectErrorCode({ ...base, app: { ...base.app, ownerRef: null } }, "invalid_field");
    expectErrorCode({ ...base, app: { ...base.app, ownerRef: " " } }, "invalid_field");

    expectErrorCode({ ...base, services: [{ ...base.services[0], parentServiceRef: "" }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], parentLineage: null }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], parentLineage: [""] }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], authPolicy: null }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], defaultHeaders: null }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], defaultHeaders: { "X-Test": null } }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], defaultHeaders: { Host: null } }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], dynamicHeaders: { "X-Id": null } }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], bucketRef: "  " }] }, "invalid_field");
    expectErrorCode({ ...base, services: [{ ...base.services[0], compiledPolicy: "bad" }] }, "invalid_field");

    expectErrorCode({ ...base, operations: [{ ...base.operations[0], protocolMeta: null }] }, "invalid_field");
    expectErrorCode({ ...base, operations: [{ ...base.operations[0], selectors: null }] }, "invalid_field");
    expectErrorCode({ ...base, operations: [{ ...base.operations[0], policy: null }] }, "invalid_field");

    expectErrorCode({ ...base, entries: [{ ...base.entries[0], handlerId: " " }] }, "invalid_field");
    expectErrorCode({ ...base, entries: [{ ...base.entries[0], description: null }] }, "invalid_field");
    expectErrorCode({ ...base, entries: [{ ...base.entries[0], dataCapabilities: null }] }, "invalid_field");
    expectErrorCode({ ...base, entries: [{ ...base.entries[0], dataCapabilities: [" "] }] }, "invalid_field");
    expectErrorCode({ ...base, entries: [{ ...base.entries[0], recovery: null }] }, "invalid_field");
    expectErrorCode({ ...base, entries: [{ ...base.entries[0], searchable: null }] }, "invalid_field");

    expectErrorCode({
      ...base,
      triggers: [{ id: "t1", kind: "event", sourceRef: "src", eventName: "", handlerEntryId: "entry_get", operationIds: [] }],
    }, "invalid_field");
    expectErrorCode({
      ...base,
      triggers: [{ id: "t1", kind: "event", sourceRef: "src", scope: " ", handlerEntryId: "entry_get", operationIds: [] }],
    }, "invalid_field");
    expectErrorCode({ ...base, delivery: { ...base.delivery, mcp: null } }, "invalid_field");
    expectErrorCode({ ...base, delivery: { ...base.delivery, mcp: { enabled: true, description: null } } }, "invalid_field");
    expectErrorCode({ ...base, delivery: { ...base.delivery, sdk: null } }, "invalid_field");
  });

  // Verify blank trigger and lifecycle references emit invalid_field before map lookup, matching Go.
  test("validateManifestV2 emits invalid_field precedence on blank trigger and lifecycle refs", () => {
    const base = minimalManifest();
    expectErrorCode({
      ...base,
      triggers: [{ id: "t1", kind: "event", sourceRef: "src", handlerEntryId: "   ", operationIds: [] }],
    }, "invalid_field");
    expectErrorCode({
      ...base,
      lifecycle: [{ phase: "connect", serviceLocalId: " ", handlerEntryId: "entry_get", operationIds: [] }],
    }, "invalid_field");
    expectErrorCode({
      ...base,
      lifecycle: [{ phase: "connect", serviceLocalId: "svc_main", handlerEntryId: "", operationIds: [] }],
    }, "invalid_field");
  });
});

// When vendored into Engine, ../../../contract-fixtures is absent, so skip cleanly instead of failing CI.
describe("manifest v2 shared fixture corpus", { skip: !fs.existsSync(fixturesDir) ? "app-v2 fixtures unavailable outside Registry repo" : false }, () => {
  // Replay every fixture listed in fixture-manifest.json and confirm the exact digest vector.
  test("matches every shared fixture outcome and canonical digest", () => {
    const inventory = JSON.parse(fs.readFileSync(path.join(fixturesDir, "fixture-manifest.json"), "utf8")) as FixtureInventory;
    assert.equal(inventory.manifest_version, 1);
    assert.ok(inventory.fixtures.length > 0);
    for (const item of inventory.fixtures) {
      const parsed: unknown = JSON.parse(fs.readFileSync(path.join(fixturesDir, item.file), "utf8"));
      // Positive fixtures must validate cleanly and match any declared canonical SHA-256 vector.
      if (item.outcome === "accepted") {
        const validated = validateManifestV2(parsed);
        assert.equal(validated.schemaVersion, 2, item.file);
        if (item.canonical_digest) {
          assert.equal(manifestV2Digest(parsed), item.canonical_digest, item.file);
        }
        continue;
      }
      expectErrorCode(parsed, item.outcome);
    }
  });
});
