import test from 'node:test';
import assert from 'node:assert/strict';
import { readFile } from 'node:fs/promises';
import {
  AppHttpError,
  AppHttpTransport,
  createAppHttpClient,
  type AppExecutionReceipt,
  type FetchLike,
  type FetchResponseLike,
} from '../src/http.js';
import { CONTROL_OR_SPACE_PATTERN, validateBoundedString } from '../src/validation.js';

const APP_FAMILY_ID = '11111111-2222-4333-8444-555555555555';
const EXPECTED_APP_ID = '22222222-3333-4444-8555-666666666666';
const BUCKET_ID = '33333333-4444-4555-8666-777777777777';
const EXECUTION_ID = '44444444-5555-4666-8777-888888888888';
const RUN_ID = '55555555-6666-4777-8888-999999999999';

/** Captured HTTP request metadata recorded by the mock fetch helper. */
interface RecordedCall {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: Record<string, unknown>;
  signal?: AbortSignal;
}

/** Create a minimal JSON FetchResponseLike for deterministic unit tests. */
function jsonResponse(status: number, body: unknown): FetchResponseLike {
  return {
    ok: status >= 200 && status < 300,
    status,
    json: async () => body,
  };
}

/** Build a sample succeeded v2 receipt envelope matching Engine's REST contract. */
function sampleReceipt(overrides: Partial<AppExecutionReceipt<unknown>> = {}): AppExecutionReceipt<unknown> {
  return {
    operation: 'createInvoice',
    appFamilyId: APP_FAMILY_ID,
    version: '1.2.3',
    executionId: EXECUTION_ID,
    status: 'succeeded',
    mode: 'live',
    output: { invoiceId: 'inv_123', paid: true },
    runId: RUN_ID,
    attempt: 1,
    readHandle: 'rh_secret_handle',
    createdAt: '2026-12-26T00:00:00.000Z',
    completedAt: '2026-12-26T00:00:01.000Z',
    ...overrides,
  };
}

/** Create a mock fetch stub that records every outbound call before returning a prepared response. */
function mockFetch(handler: (call: RecordedCall) => Promise<FetchResponseLike> | FetchResponseLike): {
  fetch: FetchLike;
  calls: RecordedCall[];
} {
  const calls: RecordedCall[] = [];
  const fetch: FetchLike = async (url, init) => {
    const call: RecordedCall = {
      url,
      method: init.method,
      headers: init.headers,
      body: JSON.parse(init.body) as Record<string, unknown>,
      signal: init.signal,
    };
    calls.push(call);
    return handler(call);
  };
  return { fetch, calls };
}

// invoke() unwraps envelope.output and supports async rotating bearer tokens and reverse-proxy prefixes.
test('invoke unwraps output on succeeded receipt and uses async token provider', async () => {
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  let tokenReads = 0;
  const client = createAppHttpClient({
    engineUrl: 'https://gateway.example.com/fused///',
    familyId: APP_FAMILY_ID,
    token: async () => {
      tokenReads++;
      return `dynamic-token-${tokenReads}`;
    },
    fetch: mock.fetch,
  });

  const output = await client.invoke<{ invoiceId: string; paid: boolean }>('createInvoice', { amount: 4200 });
  assert.deepEqual(output, { invoiceId: 'inv_123', paid: true });
  assert.equal(tokenReads, 1);
  assert.equal(mock.calls.length, 1);
  const call = mock.calls[0]!;
  assert.equal(call.url, `https://gateway.example.com/fused/v1/apps/${APP_FAMILY_ID}/executions`);
  assert.equal(call.method, 'POST');
  assert.equal(call.headers.Authorization, 'Bearer dynamic-token-1');
  assert.equal(call.headers['Content-Type'], 'application/json');
  // An omitted idempotencyKey must be populated via Web Crypto randomUUID.
  assert.match(call.headers['Idempotency-Key']!, /^[0-9a-f-]{36}$/i);
  // Optional fields must stay omitted rather than serialized as null.
  assert.deepEqual(call.body, { operation: 'createInvoice', input: { amount: 4200 } });
  assert.equal('expected_app_id' in call.body, false);
  assert.equal('bucket_id' in call.body, false);
  assert.equal('selector' in call.body, false);
  assert.equal('pagination' in call.body, false);
});

// invokeWithReceipt() returns the complete v2 receipt envelope including caller-sent idempotencyKey.
test('invokeWithReceipt returns full typed v2 receipt envelope', async () => {
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  const client = new AppHttpTransport({
    engineUrl: 'http://127.0.0.1:8080',
    familyId: 'billing-checkout',
    token: 'static-token',
    fetch: mock.fetch,
  });

  const receipt = await client.invokeWithReceipt<{ invoiceId: string; paid: boolean }>(
    'createInvoice',
    { amount: 99 },
    { idempotencyKey: 'idem-001' },
  );
  assert.equal(mock.calls[0]!.url, 'http://127.0.0.1:8080/v1/apps/billing-checkout/executions');
  assert.equal(mock.calls[0]!.headers['Idempotency-Key'], 'idem-001');
  assert.deepEqual(receipt, {
    operation: 'createInvoice',
    appFamilyId: APP_FAMILY_ID,
    version: '1.2.3',
    executionId: EXECUTION_ID,
    status: 'succeeded',
    mode: 'live',
    output: { invoiceId: 'inv_123', paid: true },
    runId: RUN_ID,
    attempt: 1,
    readHandle: 'rh_secret_handle',
    createdAt: '2026-12-26T00:00:00.000Z',
    completedAt: '2026-12-26T00:00:01.000Z',
    idempotencyKey: 'idem-001',
  });
});

// Optional routing controls serialize to Engine's snake_case wire format and support Transport.execute.
test('sends expected_app_id, bucket_id, Idempotency-Key, selector, and pagination', async () => {
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt({ output: { ok: true } })));
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    expectedAppId: EXPECTED_APP_ID,
    bucketId: BUCKET_ID,
    fetch: mock.fetch,
  });

  const result = await client.invoke(
    'listInvoices',
    { status: 'open' },
    {
      idempotencyKey: 'req-42',
      selector: {
        environment: 'production',
        endUserRef: 'cust_1',
        authType: 'oauth',
        authName: 'stripe',
        resourceId: 'res_1',
      },
      pagination: { maxPages: 3 },
    },
  );

  assert.deepEqual(result, { ok: true });
  const call = mock.calls[0]!;
  assert.equal(call.headers['Idempotency-Key'], 'req-42');
  assert.deepEqual(call.body, {
    operation: 'listInvoices',
    input: { status: 'open' },
    expected_app_id: EXPECTED_APP_ID,
    bucket_id: BUCKET_ID,
    selector: {
      environment: 'production',
      end_user_ref: 'cust_1',
      auth_type: 'oauth',
      auth_name: 'stripe',
      resource_id: 'res_1',
    },
    pagination: { max_pages: 3 },
  });

  // Verify Transport.execute delegates cleanly to invoke() using shared Selector fields.
  const viaExecute = await client.execute({
    endpoint: 'listInvoices',
    input: { status: 'paid' },
    selector: { endUserRef: 'cust_2' },
  });
  assert.deepEqual(viaExecute, { ok: true });
  assert.deepEqual(mock.calls[1]!.body.selector, { end_user_ref: 'cust_2' });
});

// Per-call options override client defaults without mutating client state.
test('per-call expectedAppId and bucketId override defaults cleanly', async () => {
  const overrideApp = '66666666-7777-4888-8999-aaaaaaaaaaaa';
  const overrideBucket = '77777777-8888-4999-8aaa-bbbbbbbbbbbb';
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    expectedAppId: EXPECTED_APP_ID,
    bucketId: BUCKET_ID,
    fetch: mock.fetch,
  });

  await client.invoke('createInvoice', {}, { expectedAppId: overrideApp, bucketId: overrideBucket });
  await client.invoke('createInvoice', {});
  assert.equal(mock.calls[0]!.body.expected_app_id, overrideApp);
  assert.equal(mock.calls[0]!.body.bucket_id, overrideBucket);
  assert.equal(mock.calls[1]!.body.expected_app_id, EXPECTED_APP_ID);
  assert.equal(mock.calls[1]!.body.bucket_id, BUCKET_ID);
});

// invoke() rejects failed and non-succeeded 2xx receipts with structured AppHttpError while invokeWithReceipt returns them.
test('failed and queued receipts throw AppHttpError from invoke but return from invokeWithReceipt', async () => {
  const failedReceipt = sampleReceipt({
    status: 'failed',
    output: undefined,
    error: { code: 'provider_timeout', message: 'Upstream timed out', details: { retryable: true } },
  });
  const failedMock = mockFetch(() => jsonResponse(200, failedReceipt));
  const failedClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: failedMock.fetch,
  });

  const returned = await failedClient.invokeWithReceipt('createInvoice', {});
  assert.equal(returned.status, 'failed');
  assert.equal(returned.error?.code, 'provider_timeout');

  await assert.rejects(
    failedClient.invoke('createInvoice', {}),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.status, 200);
      assert.equal(error.code, 'provider_timeout');
      assert.equal(error.message, 'Upstream timed out');
      assert.equal(error.executionId, EXECUTION_ID);
      assert.equal(error.appFamilyId, APP_FAMILY_ID);
      assert.equal(error.version, '1.2.3');
      assert.equal(error.envelope?.status, 'failed');
      assert.deepEqual(error.details, { retryable: true });
      return true;
    },
  );

  // HTTP 202 queued receipts also fail invoke() because no final output is ready yet.
  const queuedMock = mockFetch(() => jsonResponse(202, sampleReceipt({ status: 'queued', output: undefined, completedAt: undefined })));
  const queuedClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: queuedMock.fetch,
  });

  await assert.rejects(
    queuedClient.invoke('createInvoice', {}),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.status, 202);
      assert.equal(error.code, 'execution_queued');
      assert.equal(error.envelope?.status, 'queued');
      return true;
    },
  );
});

// Non-2xx responses, non-JSON bodies, and network failures produce structured AppHttpError instances.
test('handles HTTP error envelopes, invalid JSON, malformed receipts, and network failures', async () => {
  const httpErrMock = mockFetch(() =>
    jsonResponse(403, {
      error: { code: 'bucket_selection_denied', message: 'Bucket denied', details: { bucket_id: BUCKET_ID } },
    }),
  );
  const httpErrClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: httpErrMock.fetch,
  });

  await assert.rejects(
    httpErrClient.invoke('createInvoice', {}),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.status, 403);
      assert.equal(error.code, 'bucket_selection_denied');
      assert.equal(error.message, 'Bucket denied');
      assert.deepEqual(error.details, { bucket_id: BUCKET_ID });
      return true;
    },
  );

  const badJsonClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => ({
      ok: false,
      status: 502,
      json: async () => {
        throw new SyntaxError('Unexpected token <');
      },
    }),
  });
  await assert.rejects(
    badJsonClient.invoke('createInvoice', {}),
    (error: unknown) => error instanceof AppHttpError && error.status === 502 && error.code === 'invalid_response',
  );

  const missingStatusClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(200, { executionId: EXECUTION_ID }),
  });
  await assert.rejects(
    missingStatusClient.invoke('createInvoice', {}),
    (error: unknown) => error instanceof AppHttpError && error.status === 200 && error.code === 'invalid_response',
  );

  const networkClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => {
      throw new TypeError('fetch failed');
    },
  });
  await assert.rejects(
    networkClient.invoke('createInvoice', {}),
    (error: unknown) => error instanceof AppHttpError && error.status === 0 && error.code === 'network_error' && error.message === 'fetch failed',
  );
});

// AbortSignal prevents dispatch when pre-aborted and propagates AbortError when aborted mid-flight.
test('respects AbortSignal before and during fetch', async () => {
  const preAborted = new AbortController();
  preAborted.abort(new DOMException('Cancelled early', 'AbortError'));
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: mock.fetch,
  });

  await assert.rejects(client.invoke('createInvoice', {}, { signal: preAborted.signal }), (error: unknown) => {
    return error instanceof Error && error.name === 'AbortError';
  });
  assert.equal(mock.calls.length, 0);

  const inFlight = new AbortController();
  const abortingClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async (_url, init) => {
      assert.equal(init.signal, inFlight.signal);
      inFlight.abort(new DOMException('Aborted in flight', 'AbortError'));
      throw init.signal!.reason;
    },
  });

  await assert.rejects(abortingClient.invoke('createInvoice', {}, { signal: inFlight.signal }), (error: unknown) => {
    return error instanceof Error && error.name === 'AbortError';
  });
});

// Invalid base URLs and malformed request parameters fail before sending any network traffic.
test('rejects invalid engineUrl and malformed client/call parameters', async () => {
  const noopFetch: FetchLike = async () => jsonResponse(200, sampleReceipt());
  const badUrls = [
    '',
    ' https://engine.example.com',
    'https://engine.example.com ',
    'ftp://engine.example.com',
    'https://user:pass@engine.example.com',
    'https://token@engine.example.com',
    'https://engine.example.com?token=secret',
    'https://engine.example.com#section',
    'not-a-url',
  ];
  for (const engineUrl of badUrls) {
    assert.throws(() =>
      createAppHttpClient({
        engineUrl,
        familyId: APP_FAMILY_ID,
        token: 'static-token',
        fetch: noopFetch,
      }),
    );
  }

  assert.throws(() =>
    createAppHttpClient({
      engineUrl: 'https://engine.example.com',
      familyId: '  ',
      token: 'static-token',
      fetch: noopFetch,
    }),
  );

  assert.throws(() =>
    createAppHttpClient({
      engineUrl: 'https://engine.example.com',
      familyId: APP_FAMILY_ID,
      token: 'static-token',
      bucketId: '00000000-0000-0000-0000-000000000000',
      fetch: noopFetch,
    }),
  );

  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: noopFetch,
  });

  await assert.rejects(client.invoke('', {}), /operation/i);
  await assert.rejects(client.invoke('op', {}, { expectedAppId: 'not-a-uuid' }), /expectedAppId/);
  await assert.rejects(client.invoke('op', {}, { bucketId: 'not-a-uuid' }), /bucketId/);
  await assert.rejects(client.invoke('op', {}, { pagination: { maxPages: 0 } }), /pagination/i);
  await assert.rejects(client.invoke('op', {}, { selector: { endUserRef: '' } }), /selector/i);
  await assert.rejects(client.invoke('op', undefined), /input/i);

  const circular: Record<string, unknown> = {};
  circular.self = circular;
  await assert.rejects(client.invoke('op', circular), /JSON-serializable/i);
});

// AppHttpError carries the resolved idempotencyKey across every post-generation failure path.
test('AppHttpError exposes idempotencyKey on network, invalid JSON, non-2xx, malformed 2xx, and failed receipt errors', async () => {
  const networkClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => {
      throw new TypeError('connection reset');
    },
  });
  await assert.rejects(
    networkClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-net-1' }),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.code, 'network_error');
      assert.equal(error.idempotencyKey, 'idem-net-1');
      return true;
    },
  );

  // Auto-generated keys must still be attached so callers can correlate ambiguous transport errors.
  await assert.rejects(
    networkClient.invoke('createInvoice', {}),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.code, 'network_error');
      assert.match(error.idempotencyKey ?? '', /^[0-9a-f-]{36}$/i);
      return true;
    },
  );

  const badJsonClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => ({
      ok: false,
      status: 502,
      json: async () => {
        throw new SyntaxError('Unexpected token <');
      },
    }),
  });
  await assert.rejects(
    badJsonClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-bad-json' }),
    (error: unknown) =>
      error instanceof AppHttpError && error.code === 'invalid_response' && error.idempotencyKey === 'idem-bad-json',
  );

  // Non-2xx responses reuse readErrorBody defaults and normalize empty identity strings to undefined.
  const non2xxClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () =>
      jsonResponse(429, {
        executionId: '',
        appFamilyId: '',
        version: '',
        error: { details: { retryAfterMs: 250 } },
      }),
  });
  await assert.rejects(
    non2xxClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-429' }),
    (error: unknown) => {
      assert.ok(error instanceof AppHttpError);
      assert.equal(error.status, 429);
      assert.equal(error.code, 'request_failed');
      assert.equal(error.message, 'Engine request failed with HTTP 429');
      assert.equal(error.executionId, undefined);
      assert.equal(error.appFamilyId, undefined);
      assert.equal(error.version, undefined);
      assert.equal(error.idempotencyKey, 'idem-429');
      assert.deepEqual(error.details, { retryAfterMs: 250 });
      return true;
    },
  );

  const nonObjectClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(200, 'not-an-object'),
  });
  await assert.rejects(
    nonObjectClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-non-obj' }),
    (error: unknown) =>
      error instanceof AppHttpError && error.code === 'invalid_response' && error.idempotencyKey === 'idem-non-obj',
  );

  const missingStatusClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(200, { executionId: EXECUTION_ID }),
  });
  await assert.rejects(
    missingStatusClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-missing-status' }),
    (error: unknown) =>
      error instanceof AppHttpError && error.code === 'invalid_response' && error.idempotencyKey === 'idem-missing-status',
  );

  const failedReceiptClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(200, sampleReceipt({ status: 'failed', output: undefined })),
  });
  await assert.rejects(
    failedReceiptClient.invoke('createInvoice', {}, { idempotencyKey: 'idem-failed-receipt' }),
    (error: unknown) =>
      error instanceof AppHttpError && error.code === 'execution_failed' && error.idempotencyKey === 'idem-failed-receipt',
  );
});

// Constructor snapshots prevent post-construction mutation of default selector/pagination, and input is serialized once.
test('snapshots default selector and pagination and serializes input only once', async () => {
  const selector = { endUserRef: 'cust_initial' };
  const pagination = { maxPages: 2 };
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    selector,
    pagination,
    fetch: mock.fetch,
  });

  // Mutate caller-owned objects after construction to simulate attempted validation bypass.
  selector.endUserRef = '';
  pagination.maxPages = 0;

  let serializeCalls = 0;
  const input = {
    /** Count JSON.stringify visits to guarantee input is never serialized twice. */
    toJSON() {
      serializeCalls++;
      return { amount: 1500 };
    },
  };

  await client.invoke('createInvoice', input);
  assert.equal(serializeCalls, 1);
  assert.deepEqual(mock.calls[0]!.body, {
    operation: 'createInvoice',
    selector: { end_user_ref: 'cust_initial' },
    pagination: { max_pages: 2 },
    input: { amount: 1500 },
  });
});

// Edge-purity invariant: the compiled ./http and shared ./validation modules must stay free of Node and gRPC dependencies.
test('built dist/src/http.js and dist/src/validation.js are edge-pure with zero node: or @grpc/ imports', async () => {
  for (const relativePath of ['../src/http.js', '../src/validation.js']) {
    const source = await readFile(new URL(relativePath, import.meta.url), 'utf8');
    assert.doesNotMatch(source, /node:/, relativePath);
    assert.doesNotMatch(source, /@grpc\//, relativePath);
    assert.doesNotMatch(source, /\brequire\s*\(/, relativePath);
    assert.doesNotMatch(source, /\bBuffer\b/, relativePath);
    assert.doesNotMatch(source, /\bprocess\b/, relativePath);
  }
});

// Package manifest invariant: HTTP thin SDK installs must not pull mandatory @grpc/* dependencies or require Node 24+.
test('@fused/runtime package.json targets Node >=20.0.0 with zero mandatory gRPC dependencies', async () => {
  const pkgRaw = await readFile(new URL('../../package.json', import.meta.url), 'utf8');
  const pkg = JSON.parse(pkgRaw) as Record<string, any>;
  assert.equal(pkg.engines?.node, '>=20.0.0');
  assert.equal(pkg.dependencies, undefined);
  assert.equal(pkg.peerDependenciesMeta?.['@grpc/grpc-js']?.optional, true);
  assert.equal(pkg.peerDependenciesMeta?.['@grpc/proto-loader']?.optional, true);
  assert.ok(pkg.exports?.['./http']);
  assert.ok(pkg.exports?.['./validation']);
});

// Tuneable idempotencyMode ("on" | "off" | "required") and caller opt-out control header allocation and error metadata.
test('supports tuneable idempotencyMode and caller idempotency opt-out', async () => {
  const mock = mockFetch(() => jsonResponse(200, sampleReceipt()));
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: mock.fetch,
  });

  // Explicit mode "on" auto-generates a distinct UUIDv4 key per logical call.
  const firstOn = await client.invokeWithReceipt('op', {}, { idempotencyMode: 'on' });
  const secondOn = await client.invokeWithReceipt('op', {}, { idempotencyMode: 'on' });
  assert.match(firstOn.idempotencyKey ?? '', /^[0-9a-f-]{36}$/i);
  assert.match(secondOn.idempotencyKey ?? '', /^[0-9a-f-]{36}$/i);
  assert.notEqual(firstOn.idempotencyKey, secondOn.idempotencyKey);
  assert.equal(mock.calls[0]!.headers['Idempotency-Key'], firstOn.idempotencyKey);
  assert.equal(mock.calls[1]!.headers['Idempotency-Key'], secondOn.idempotencyKey);

  // Caller opt-out on mode "on" omits Idempotency-Key from both header and receipt.
  const optedOut = await client.invokeWithReceipt('op', {}, { idempotencyMode: 'on', idempotency: false });
  assert.equal('Idempotency-Key' in mock.calls[2]!.headers, false);
  assert.equal(optedOut.idempotencyKey, undefined);

  // Mode "off" omits Idempotency-Key unless the caller supplies an explicit key.
  const offReceipt = await client.invokeWithReceipt('op', {}, { idempotencyMode: 'off' });
  assert.equal('Idempotency-Key' in mock.calls[3]!.headers, false);
  assert.equal(offReceipt.idempotencyKey, undefined);

  const offWithExplicit = await client.invokeWithReceipt(
    'op',
    {},
    { idempotencyMode: 'off', idempotencyKey: 'explicit-off-1' },
  );
  assert.equal(mock.calls[4]!.headers['Idempotency-Key'], 'explicit-off-1');
  assert.equal(offWithExplicit.idempotencyKey, 'explicit-off-1');

  // Mode "required" rejects caller opt-out without an explicit key before hitting fetch.
  const callsBeforeReject = mock.calls.length;
  await assert.rejects(
    client.invoke('op', {}, { idempotencyMode: 'required', idempotency: false }),
    /idempotency key is required/i,
  );
  assert.equal(mock.calls.length, callsBeforeReject);

  // Mode "required" still auto-generates when caller does not opt out, and honors explicit key even with idempotency: false.
  const reqAuto = await client.invokeWithReceipt('op', {}, { idempotencyMode: 'required' });
  assert.match(reqAuto.idempotencyKey ?? '', /^[0-9a-f-]{36}$/i);
  const reqExplicit = await client.invokeWithReceipt(
    'op',
    {},
    { idempotencyMode: 'required', idempotency: false, idempotencyKey: 'explicit-req-1' },
  );
  assert.equal(reqExplicit.idempotencyKey, 'explicit-req-1');
  assert.equal(mock.calls[mock.calls.length - 1]!.headers['Idempotency-Key'], 'explicit-req-1');

  // Invalid mode or non-boolean opt-out fails loudly before network dispatch.
  const callsBeforeInvalid = mock.calls.length;
  await assert.rejects(
    client.invoke('op', {}, { idempotencyMode: 'invalid' as 'on' }),
    /idempotencyMode/i,
  );
  await assert.rejects(
    client.invoke('op', {}, { idempotency: 'false' as unknown as boolean }),
    /idempotency option/i,
  );
  assert.equal(mock.calls.length, callsBeforeInvalid);

  // Error envelopes on mode "off" leave AppHttpError.idempotencyKey undefined rather than inventing a key.
  const errClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(500, { error: { code: 'boom', message: 'Boom' } }),
  });
  await assert.rejects(
    errClient.invoke('op', {}, { idempotencyMode: 'off' }),
    (error: unknown) => error instanceof AppHttpError && error.idempotencyKey === undefined,
  );

  // Empty server-echoed idempotencyKey never masks the client fallback key on 2xx or non-2xx responses.
  const emptyEchoClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(200, sampleReceipt({ idempotencyKey: '' })),
  });
  const emptyEchoReceipt = await emptyEchoClient.invokeWithReceipt('op', {}, { idempotencyKey: 'fallback-2xx' });
  assert.equal(emptyEchoReceipt.idempotencyKey, 'fallback-2xx');

  // Non-2xx responses prefer a non-empty server-echoed key and fall back when the echoed key is blank.
  const serverKeyErrClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(500, { idempotencyKey: 'server-err-key', error: { code: 'boom', message: 'Boom' } }),
  });
  await assert.rejects(
    serverKeyErrClient.invoke('op', {}, { idempotencyKey: 'client-err-key' }),
    (error: unknown) => error instanceof AppHttpError && error.idempotencyKey === 'server-err-key',
  );
  const blankKeyErrClient = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => jsonResponse(500, { idempotencyKey: '', error: { code: 'boom', message: 'Boom' } }),
  });
  await assert.rejects(
    blankKeyErrClient.invoke('op', {}, { idempotencyKey: 'client-fallback-err' }),
    (error: unknown) => error instanceof AppHttpError && error.idempotencyKey === 'client-fallback-err',
  );

  // validateBoundedString guards against non-string runtime values before regex or UTF-8 checks.
  assert.throws(
    () => validateBoundedString(123 as unknown as string, 256, CONTROL_OR_SPACE_PATTERN, 'Invalid key'),
    /Invalid key/,
  );
});

// Ambiguous network failures never trigger hidden automatic retries inside AppHttpTransport.
test('performs zero hidden retries on network errors', async () => {
  let attempts = 0;
  const client = createAppHttpClient({
    engineUrl: 'https://engine.example.com',
    familyId: APP_FAMILY_ID,
    token: 'static-token',
    fetch: async () => {
      attempts++;
      throw new TypeError('socket hang up');
    },
  });
  await assert.rejects(
    client.invoke('op', {}, { idempotencyMode: 'on' }),
    (error: unknown) => error instanceof AppHttpError && error.code === 'network_error',
  );
  assert.equal(attempts, 1);
});
