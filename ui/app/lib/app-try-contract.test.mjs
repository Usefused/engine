import assert from 'node:assert/strict';
import test from 'node:test';
import { appTryOperations, appTryRequest } from './app-try-contract.ts';
import { compileInputContract, validateInputText } from './schedule-input-validation.ts';

/** Models immutable exported operation branches with a shared component reference and visibility tags. */
function document() {
  return {
    'x-fused-app-id': 'version',
    paths: {
      '/v1/apps/{app_id}/executions': {
        post: {
          requestBody: {
            content: {
              'application/json': {
                schema: {
                  oneOf: [
                    { $ref: '#/components/schemas/Lookup' },
                    { $ref: '#/components/schemas/Notify' },
                    { $ref: '#/components/schemas/InternalPost' },
                  ],
                },
              },
            },
          },
        },
      },
    },
    components: {
      schemas: {
        Lookup: { properties: { operation: { const: 'lookup' }, selector: {}, bucket_id: { enum: ['bucket'], 'x-fused-bucket-names': { bucket: 'Sandbox' } }, input: { type: 'object', required: ['count'], properties: { count: { $ref: '#/components/schemas/Count' }, enabled: { type: 'boolean' } }, additionalProperties: false } } },
        Count: { type: 'integer', minimum: 1 },
        Notify: { properties: { operation: { const: 'billing.notify' }, input: { type: 'object', properties: { person: { $ref: '#/$defs/Person' } }, $defs: { Person: { type: 'string' } } } } },
        InternalPost: { 'x-fused-visibility': 'internal', properties: { operation: { const: 'slack.postMessage' }, input: { type: 'object' } } },
      },
    },
  };
}

// Shared component references, authored local definitions, and Manifest v2 export allowlists drive Try forms.
test('exact schemas drive typed forms across multi-operation exports while hiding internal operations', () => {
  const physicalOps = appTryOperations(document(), 'version', false);
  assert.deepEqual(physicalOps.map(item => item.name), ['lookup', 'billing.notify', 'slack.postMessage']);
  assert.deepEqual(physicalOps[0].buckets, [{ id: 'bucket', name: 'Sandbox' }]);
  const validator = compileInputContract(physicalOps[0].input);
  assert.equal(validator.warning, undefined);
  assert.equal(validateInputText('{"count":0}', validator).issues.length, 1);
  assert.equal(validateInputText('{"count":1,"enabled":false}', validator).issues.length, 0);

  // Unified Apps omit internal-only branches and honor explicit public export lists.
  const unifiedAll = appTryOperations(document(), 'version', true);
  assert.deepEqual(unifiedAll.map(item => item.name), ['lookup', 'billing.notify']);
  const unifiedScoped = appTryOperations(document(), 'version', true, ['billing.notify']);
  assert.deepEqual(unifiedScoped.map(item => item.name), ['billing.notify']);
  assert.equal(validateInputText('{"person":2}', compileInputContract(unifiedScoped[0].input)).issues.length, 1);

  // Explicit empty publicExports fails closed instead of falling back to OpenAPI metadata or non-internal branches.
  const advertised = { ...document(), 'x-fused-public-operations': ['lookup'] };
  assert.throws(() => appTryOperations(advertised, 'version', true, []), /missing or ambiguous/);
});

// Invalid contracts cannot become permissive empty forms or external schema fetches.
test('rejects foreign, duplicate, broken and remote operation contracts', () => {
  assert.throws(() => appTryOperations(document(), 'foreign', false), /version changed/);
  for (const ref of ['https://example.com/schema', '#/missing', '#/components/schemas/Lookup']) {
    const invalid = document(); invalid.components.schemas.Lookup = { $ref: ref };
    assert.throws(() => appTryOperations(invalid, 'version', false), /unavailable|resolved|identity/);
  }
  const duplicate = document(); duplicate.components.schemas.Notify.properties.operation.const = 'lookup';
  assert.throws(() => appTryOperations(duplicate, 'version', false), /ambiguous/);
});

// Routing controls never pollute input, broaden bucket scope, or follow a new Unified App version silently.
test('builds exact REST and Unified App requests with isolated routing', () => {
  const [physical, unified] = appTryOperations(document(), 'version', true);
  assert.deepEqual(appTryRequest(physical, { count: 1, enabled: false }, 'bucket', 'version', false, { end_user_ref: 'alice', resource_id: '' }), { operation: 'lookup', input: { count: 1, enabled: false }, bucket_id: 'bucket', selector: { end_user_ref: 'alice' } });
  assert.deepEqual(appTryRequest(unified, { person: 'Alice' }, '', 'version', true, {}), { operation: 'billing.notify', input: { person: 'Alice' }, expected_app_id: 'version' });
  assert.throws(() => appTryRequest(physical, {}, 'unapproved', 'version', false, {}), /permitted/);
});
