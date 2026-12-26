import assert from 'node:assert/strict';
import test from 'node:test';
import { unifiedAppContract, unifiedAppOperations } from './unified-app-io.ts';

// Mirrors Engine's multi-operation OpenAPI envelope while keeping authored schemas independently rooted.
function document(branches, extra = {}) {
  return {
    ...extra,
    paths: {
      '/v1/apps/{app_id}/executions': {
        post: {
          requestBody: { content: { 'application/json': { schema: { oneOf: branches.map((b) => ({ $ref: `#/components/schemas/${b.key}Req` })) } } } },
          responses: { '200': { content: { 'application/json': { schema: { oneOf: branches.map((b) => ({ $ref: `#/components/schemas/${b.key}Res` })) } } } } },
        },
      },
    },
    components: {
      schemas: Object.fromEntries(
        branches.flatMap((b) => [
          [`${b.key}Req`, { ...(b.visibility ? { 'x-fused-visibility': b.visibility } : {}), properties: { operation: { const: b.operation }, input: b.input } }],
          [`${b.key}Res`, { properties: { operation: { const: b.operation }, executionId: { type: 'string' }, output: b.output } }],
        ]),
      ),
    },
  };
}

// Authored constraints and references survive extraction for both single- and multi-operation v2 catalogs.
test('extracts multi-operation public schemas with nested definitions intact', () => {
  const input = { type: 'object', required: ['email'], properties: { email: { type: 'string', format: 'email' }, customer: { $ref: '#/$defs/Customer' } }, $defs: { Customer: { type: 'object' } } };
  const output = { type: 'object', properties: { checkoutUrl: { type: 'string', format: 'uri' } } };
  const doc = document([
    { key: 'Notify', operation: 'billing.notify', input, output },
    { key: 'Get', operation: 'customers.get', input: {}, output: false },
    { key: 'Internal', operation: 'slack.postMessage', input: {}, output: {}, visibility: 'internal' },
  ]);
  const all = unifiedAppOperations(doc);
  assert.deepEqual(all.map((item) => item.operation), ['billing.notify', 'customers.get']);
  assert.deepEqual(unifiedAppContract(doc, 'billing.notify'), { operation: 'billing.notify', input, output });
  assert.deepEqual(unifiedAppContract(doc, 'customers.get'), { operation: 'customers.get', input: {}, output: false });
  assert.deepEqual(unifiedAppContract(doc, undefined, ['customers.get']), { operation: 'customers.get', input: {}, output: false });
});

// Missing, ambiguous, or filtered-out contracts produce an error rather than fabricated empty fields.
test('rejects unavailable, missing, and ambiguous contracts', () => {
  assert.throws(() => unifiedAppContract({}), /unavailable/);
  assert.throws(() => unifiedAppContract(document([{ key: 'A', operation: 'billing.notify', input: {}, output: undefined }])), /unavailable/);
  assert.throws(() => unifiedAppContract(document([{ key: 'A', operation: 'billing.notify', input: {}, output: {} }]), 'missing.op'), /unavailable/);
  const duplicate = document([
    { key: 'A', operation: 'billing.notify', input: {}, output: {} },
    { key: 'B', operation: 'billing.notify', input: {}, output: {} },
  ]);
  assert.throws(() => unifiedAppOperations(duplicate), /ambiguous/);
});

// Invalid reference envelopes never trigger remote requests or unbounded traversal.
test('rejects broken, external, and cyclic references', () => {
  for (const reference of ['#/missing', 'https://example.com/schema', '#/components/schemas/AReq']) {
    const invalid = document([{ key: 'A', operation: 'billing.notify', input: {}, output: {} }]);
    invalid.components.schemas.AReq = { $ref: reference };
    assert.throws(() => unifiedAppContract(invalid), /unavailable|could not be resolved/);
  }
});

// An explicit empty export list fails closed instead of falling back to OpenAPI metadata or non-internal branches.
test('fails closed when caller supplies an empty publicExports array', () => {
  const doc = document(
    [
      { key: 'Notify', operation: 'billing.notify', input: {}, output: {} },
      { key: 'Internal', operation: 'slack.postMessage', input: {}, output: {}, visibility: 'internal' },
    ],
    { 'x-fused-public-operations': ['billing.notify'] },
  );
  assert.throws(() => unifiedAppOperations(doc, []), /unavailable/);
  assert.throws(() => unifiedAppContract(doc, undefined, []), /unavailable/);
});
