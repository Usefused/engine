# App Manifest v2 Contract Fixtures

These JSON documents define the language-neutral compatibility boundary for
Fused App Manifest v2 (`schemaVersion: 2`). Registry (Go), Engine, CLI, and the
TypeScript compiler/validator all validate against the same schema, invariants,
and `fused-canonical-json-v1` digest rules.

## Files

- `manifest-v2.schema.json`: JSON Schema (draft 2020-12) describing the closed
  Manifest v2 shape (`additionalProperties: false` on every structured object).
- `fixture-manifest.json`: Inventory consumed by both Go and TypeScript contract
  tests. Each fixture declares `"outcome": "accepted"` or a stable rejection
  error code.
- `positive_*.json`: Valid manifests covering minimal apps, multi-entry support
  workflows, automatic snapshots with recovery policy, lifecycle hooks and
  triggers, cross-app calls, and a canonical JSON SHA-256 digest vector.
- `negative_*.json`: Invalid manifests protecting every critical boundary
  check, each mapped to its stable error code.

## Core Rules

1. Input size MUST NOT exceed 1 MiB (`1048576` bytes), valid UTF-8, single JSON
   value with no trailing tokens and no duplicate decoded object keys.
2. `schemaVersion` MUST equal integer `2`.
3. Unknown fields on any structured object are rejected (`unknown_field`).
4. Operations are capped at 64 (`too_many_operations`) with unique `id` and
   unique `(service, operation)` pairs.
5. Every `serviceLocalId`, `operationId`, `nativeOperationId`, `handlerEntryId`,
   export `entryId`, and `calledAppExports` reference must resolve.
6. `approvedEntryCalls` must form a DAG (self-cycles and indirect cycles are
   rejected with `entry_call_cycle`).
7. `searchable` allows at most 32 safe dotted paths (depth 1..4), rejecting
   prototype segments, duplicates, and prefix collisions.
8. `snapshot: true` requires an explicit `recovery` policy
   (`snapshot_without_recovery`).
9. `defaultHeaders` rejects invalid header names, CR/LF characters, and
   protected transport headers (`protected_default_header`).
10. `exports` requires every key to match
    `^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`, rejects prototype
    segments (`__proto__`, `constructor`, `prototype`), rejects the 7 reserved
    JS control names (`then`, `toString`, `valueOf`, `hasOwnProperty`,
    `isPrototypeOf`, `propertyIsEnumerable`, `toLocaleString`), and rejects
    ambiguous prefix collisions such as `a` and `a.b`.
11. Canonical digest is lowercase `sha256:<hex>` computed over
    `fused-canonical-json-v1` UTF-8 bytes.

All fixtures contain provider-neutral synthetic identifiers and contain zero
secrets or real credentials.
