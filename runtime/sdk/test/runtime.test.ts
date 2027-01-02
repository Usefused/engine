import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { readFile } from 'node:fs/promises';
import {
  createFused,
  FusedRuntimeError,
  validateEngineOrigin,
  type FusedRuntimeOptions,
} from '../src/runtime.js';

interface RecordedRequest {
  method: string;
  url: string;
  headers: http.IncomingHttpHeaders;
  bodyText: string;
}

type MockHandler = (
  req: http.IncomingMessage,
  res: http.ServerResponse,
  recorded: RecordedRequest,
) => void | Promise<void>;

/** Read the full UTF-8 request body from a local loopback HTTP test request. */
async function readRequestBody(req: http.IncomingMessage): Promise<string> {
  const chunks: Buffer[] = [];
  for await (const chunk of req) {
    // Normalize string or Buffer chunks emitted by Node's IncomingMessage stream.
    chunks.push(typeof chunk === 'string' ? Buffer.from(chunk) : chunk);
  }
  return Buffer.concat(chunks).toString('utf8');
}

/** Start an isolated loopback HTTP Engine mock server and register deterministic cleanup. */
async function startMockEngine(
  t: test.TestContext,
  handler: MockHandler,
  overrides: Partial<Omit<FusedRuntimeOptions, 'engineUrl' | 'token'>> = {},
) {
  const requests: RecordedRequest[] = [];
  const server = http.createServer(async (req, res) => {
    const bodyText = await readRequestBody(req);
    const recorded: RecordedRequest = {
      method: req.method ?? '',
      url: req.url ?? '',
      headers: { ...req.headers },
      bodyText,
    };
    requests.push(recorded);
    try {
      await handler(req, res, recorded);
    } catch {
      // Surface unexpected mock-handler failures cleanly instead of hanging test sockets.
      if (!res.headersSent) {
        res.statusCode = 500;
        res.end();
      }
    }
  });

  // Bind to an ephemeral loopback port so parallel tests never collide.
  const port = await new Promise<number>((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const address = server.address();
      // Ensure Node returned a structured TCP address before building the origin URL.
      if (!address || typeof address === 'string') {
        reject(new Error('Failed to bind ephemeral loopback port'));
        return;
      }
      resolve(address.port);
    });
  });

  // Close the mock server and destroy idle keep-alive sockets after each test.
  t.after(async () => {
    server.closeAllConnections();
    await new Promise<void>(resolve => server.close(() => resolve()));
  });

  const origin = `http://127.0.0.1:${port}`;
  const client = createFused({
    engineUrl: origin,
    token: 'fused-root-test-token-secret',
    timeoutMs: 2000,
    maxResponseBytes: 4096,
    ...overrides,
  });

  return { origin, client, requests, server };
}

/** Write a JSON HTTP response from a mock Engine route handler. */
function sendJson(res: http.ServerResponse, status: number, payload: unknown): void {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' });
  res.end(JSON.stringify(payload));
}

// Happy-path flat-catalog execution across native operations and composed app capabilities.
test('call dispatches POST /v1/execute with auth, selectors, pagination, Prefer headers, and discriminated status receipts', async t => {
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    assert.equal(recorded.method, 'POST');
    assert.equal(recorded.url, '/v1/execute');
    assert.equal(recorded.headers.authorization, 'Bearer fused-root-test-token-secret');
    assert.equal(recorded.headers['content-type'], 'application/json');

    const body = JSON.parse(recorded.bodyText);
    // Return distinct envelopes per operation to test both completed unwrapping and pending receipts.
    if (body.operation === 'acme-billing:getInvoice') {
      sendJson(res, 200, {
        executionId: 'exec_invoice_1',
        operation: body.operation,
        kind: 'service',
        status: 'succeeded',
        output: { id: 'inv_123', amountCents: 4200 },
        bucket_id: 'bucket_prod',
        token_id: 'tok_root',
        parent_token_id: null,
      });
      return;
    }
    // Return an async pending receipt for the composed refund capability to test executeRaw vs call().
    if (body.operation === 'billing-ops:refundInvoice') {
      sendJson(res, 202, {
        execution_id: 'exec_refund_2',
        operation: body.operation,
        kind: 'app',
        status: 'pending',
        read_handle: 'handle_abc123',
        replayed: false,
        attempt: 1,
        created_at: '2026-12-28T22:00:00Z',
      });
      return;
    }
    // Return a falsy boolean output under status "completed" to prove unwrapping preserves falsy values.
    if (body.operation === 'acme-billing:checkFlag') {
      sendJson(res, 200, {
        executionId: 'exec_flag_3',
        status: 'completed',
        output: false,
      });
      return;
    }
    // Return a queued receipt to verify `call()` maps `queued` to retryable EXECUTION_PENDING.
    if (body.operation === 'billing-ops:queuedJob') {
      sendJson(res, 202, {
        executionId: 'exec_queued_4',
        status: 'queued',
      });
      return;
    }
    // Return an indeterminate receipt to verify `call()` fails closed as non-retryable EXECUTION_INDETERMINATE.
    if (body.operation === 'billing-ops:uncertainWrite') {
      sendJson(res, 200, {
        executionId: 'exec_indeterminate_5',
        status: 'indeterminate',
        statusCode: 504,
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'operation_not_found' } });
  });

  // Never expose bearer token credentials or the removed executeRaw method on the client.
  assert.equal('token' in mock.client, false);
  assert.equal('executeRaw' in mock.client, false);
  assert.equal(JSON.stringify(mock.client).includes('fused-root-test-token-secret'), false);

  const invoiceRes = await mock.client.call<{ id: string; amountCents: number }>(
    'acme-billing:getInvoice',
    { invoiceId: 'inv_123' },
    {
      idempotencyKey: 'idem-invoice-1',
      selector: {
        endUserRef: 'cust_42',
        authType: 'oauth2',
        authName: 'acme_oauth',
        resourceId: 'res_9',
        environment: 'prod',
      },
      pagination: { maxPages: 3 },
      waitSeconds: 10,
    },
  );
  assert.equal(invoiceRes.status, 'succeeded');
  assert.equal(invoiceRes.executionId, 'exec_invoice_1');
  assert.deepEqual(invoiceRes.output, { id: 'inv_123', amountCents: 4200 });

  const firstBody = JSON.parse(mock.requests[0]!.bodyText);
  assert.deepEqual(firstBody, {
    operation: 'acme-billing:getInvoice',
    input: { invoiceId: 'inv_123' },
    selector: {
      end_user_ref: 'cust_42',
      auth_type: 'oauth2',
      auth_name: 'acme_oauth',
      resource_id: 'res_9',
      environment: 'prod',
    },
    pagination: { max_pages: 3 },
  });
  assert.equal(mock.requests[0]!.headers['idempotency-key'], 'idem-invoice-1');
  assert.equal(mock.requests[0]!.headers.prefer, 'wait=10');

  // Async pending executions return a pending receipt carrying executionId and readHandle without throwing.
  const pendingRes = await mock.client.call(
    'billing-ops:refundInvoice',
    { invoiceId: 'inv_123', reason: 'duplicate_charge' },
    { async: true, waitSeconds: 0 },
  );
  assert.deepEqual(pendingRes, {
    executionId: 'exec_refund_2',
    operation: 'billing-ops:refundInvoice',
    kind: 'app',
    status: 'pending',
    readHandle: 'handle_abc123',
    replayed: false,
    attempt: 1,
    createdAt: '2026-12-28T22:00:00Z',
  });
  assert.equal(mock.requests[1]!.headers.prefer, 'respond-async, wait=0');

  // Omitted input serializes as `{}` and falsy completed outputs such as `false` survive intact on receipt.output.
  const flagRes = await mock.client.call<boolean>('acme-billing:checkFlag');
  assert.equal(flagRes.status, 'completed');
  assert.equal(flagRes.output, false);
  assert.deepEqual(JSON.parse(mock.requests[2]!.bodyText), {
    operation: 'acme-billing:checkFlag',
    input: {},
  });

  // Queued executions return a queued receipt cleanly without fabricating output.
  const queuedRes = await mock.client.call('billing-ops:queuedJob', {});
  assert.equal(queuedRes.status, 'queued');
  assert.equal(queuedRes.executionId, 'exec_queued_4');

  // Indeterminate executions return an indeterminate receipt with a synthesized non-retryable error detail.
  const indetRes = await mock.client.call('billing-ops:uncertainWrite', {});
  assert.equal(indetRes.status, 'indeterminate');
  assert.equal(indetRes.statusCode, 504);
  assert.equal(indetRes.executionId, 'exec_indeterminate_5');
  assert.deepEqual(indetRes.error, { code: 'EXECUTION_INDETERMINATE', retryable: false });
});

// Catalog discovery must normalize both camelCase and snake_case Engine schemas and reject malformed shapes.
test('catalog fetches GET /v1/catalog and normalizes operations and events', async t => {
  let mode: 'valid' | 'invalid' = 'valid';
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    assert.equal(recorded.method, 'GET');
    assert.equal(recorded.url, '/v1/catalog');
    assert.equal(recorded.headers.authorization, 'Bearer fused-root-test-token-secret');
    // Alternate valid and malformed responses to verify fail-closed catalog parsing.
    if (mode === 'valid') {
      sendJson(res, 200, {
        schema_version: '1',
        transports: ['runtime', 'mcp'],
        operations: [
          {
            operation: 'acme-billing:getInvoice',
            kind: 'service',
            target: 'acme-billing',
            version: '1.0.0',
            description: 'Fetch one invoice',
            idempotency: 'on',
            input_schema: { type: 'object', properties: { invoiceId: { type: 'string' } } },
            output_schema: { type: 'object', properties: { id: { type: 'string' } } },
            input_optional: false,
          },
        ],
        events: [
          {
            event: 'github/repo-a:push',
            service: 'github',
            webhook_name: 'repo-a',
            description: 'Push event',
            payload_schema: { type: 'object' },
          },
        ],
      });
      return;
    }
    sendJson(res, 200, { operations: 'not-an-array' });
  });

  const catalog = await mock.client.catalog();
  assert.deepEqual(catalog, {
    schemaVersion: '1',
    transports: ['runtime', 'mcp'],
    operations: [
      {
        operation: 'acme-billing:getInvoice',
        kind: 'service',
        target: 'acme-billing',
        version: '1.0.0',
        description: 'Fetch one invoice',
        idempotency: 'on',
        inputSchema: { type: 'object', properties: { invoiceId: { type: 'string' } } },
        outputSchema: { type: 'object', properties: { id: { type: 'string' } } },
        inputOptional: false,
      },
    ],
    events: [
      {
        event: 'github/repo-a:push',
        service: 'github',
        webhookName: 'repo-a',
        description: 'Push event',
        payloadSchema: { type: 'object' },
      },
    ],
  });

  mode = 'invalid';
  await assert.rejects(
    mock.client.catalog(),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_RESPONSE_INVALID',
  );
});

// Durable execution lookup and rerun endpoints must encode IDs safely and forward headers.
test('executions.get and executions.rerun hit execution routes and reject malformed IDs locally', async t => {
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    // Route GET vs POST rerun requests against the encoded execution ID path.
    if (recorded.method === 'GET' && recorded.url === '/v1/executions/exec_01%3Aalpha') {
      assert.equal(recorded.headers['x-execution-read-handle'], 'rh_secret_handle');
      sendJson(res, 200, {
        executionId: 'exec_01:alpha',
        status: 'succeeded',
        output: { refundId: 'ref_77' },
        completedAt: '2026-12-28T22:10:00Z',
      });
      return;
    }
    // Verify rerun POST includes encoded execution ID, read handle, idempotency key, Prefer header, and empty JSON body.
    if (recorded.method === 'POST' && recorded.url === '/v1/executions/exec_01%3Aalpha/rerun') {
      assert.equal(recorded.headers['x-execution-read-handle'], 'rh_rerun_handle');
      assert.equal(recorded.headers['idempotency-key'], 'rerun-key-1');
      assert.equal(recorded.headers.prefer, 'respond-async, wait=5');
      assert.equal(recorded.bodyText, '{}');
      sendJson(res, 202, {
        executionId: 'exec_01:alpha',
        status: 'running',
        attempt: 2,
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'execution_not_found' } });
  });

  const fetched = await mock.client.executions.get<{ refundId: string }>('exec_01:alpha', {
    readHandle: 'rh_secret_handle',
  });
  assert.deepEqual(fetched, {
    executionId: 'exec_01:alpha',
    status: 'succeeded',
    output: { refundId: 'ref_77' },
    completedAt: '2026-12-28T22:10:00Z',
  });

  const rerun = await mock.client.executions.rerun('exec_01:alpha', {
    readHandle: 'rh_rerun_handle',
    idempotencyKey: 'rerun-key-1',
    async: true,
    waitSeconds: 5,
  });
  assert.deepEqual(rerun, {
    executionId: 'exec_01:alpha',
    status: 'running',
    attempt: 2,
  });

  // Path traversal, unsafe punctuation, non-ASCII IDs, and non-ASCII headers must fail locally with zero HTTP requests.
  const priorCount = mock.requests.length;
  for (const invalidId of ['', '..', '../tokens', 'a/b', 'exec id', '-leading', 'exec?x=1', 'exec#frag', 'execé']) {
    await assert.rejects(mock.client.executions.get(invalidId), /executionId/);
    await assert.rejects(mock.client.executions.rerun(invalidId), /executionId/);
  }
  for (const badHandle of ['handle-café', 'handle-🔑', 'handle space', 'handle\r\nX: 1']) {
    await assert.rejects(mock.client.executions.get('exec_01', { readHandle: badHandle }), /readHandle/);
    await assert.rejects(mock.client.executions.rerun('exec_01', { readHandle: badHandle }), /readHandle/);
  }
  await assert.rejects(
    mock.client.executions.rerun('exec_01', { idempotencyKey: 'idem-café' }),
    /idempotency key/,
  );
  assert.equal(mock.requests.length, priorCount);
});

// Substitute token delegation must serialize §3.1 snake_case JSON, reject depth-2 403s, and validate locally.
test('tokens.createSubstitute maps §3.1 wire JSON, handles 403 delegation denial, and validates locally', async t => {
  let responseMode: 'ok' | 'forbidden' | 'anomalous_true' | 'anomalous_string' | 'anomalous_number' = 'ok';
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    assert.equal(recorded.method, 'POST');
    assert.equal(recorded.url, '/v1/tokens/substitute');
    assert.equal(recorded.headers.authorization, 'Bearer fused-root-test-token-secret');

    // Simulate successful mint, depth-2 403 rejection, and anomalous server responses violating depth-1.
    if (responseMode === 'forbidden') {
      sendJson(res, 403, {
        error: {
          code: 'token_delegation_forbidden',
          message: 'substitute token secret_hash_xyz cannot delegate further',
        },
      });
      return;
    }
    // Return an anomalous delegable substitute token to prove the client enforces depth-1 invariants.
    if (responseMode === 'anomalous_true') {
      sendJson(res, 201, {
        token: 'fused-sub-bad',
        token_id: 'tok_sub_bad',
        parent_token_id: 'tok_root',
        can_delegate: true,
      });
      return;
    }
    // Return a non-boolean string `can_delegate` to verify strict `=== false` enforcement.
    if (responseMode === 'anomalous_string') {
      sendJson(res, 201, {
        token: 'fused-sub-bad',
        id: 'tok_sub_bad_str',
        parent_token_id: 'tok_root',
        can_delegate: 'true',
      });
      return;
    }
    // Return a numeric `can_delegate` value to verify non-boolean values fail closed.
    if (responseMode === 'anomalous_number') {
      sendJson(res, 201, {
        token: 'fused-sub-bad',
        id: 'tok_sub_bad_num',
        parent_token_id: 'tok_root',
        can_delegate: 1,
      });
      return;
    }
    sendJson(res, 201, {
      token: 'fused-sub-ephemeral-secret',
      id: 'tok_sub_1',
      parent_token_id: 'tok_root_1',
      name: 'triage-agent-session-4821',
      allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
      version_pins: { 'acme-billing': '1.0.0' },
      events: [],
      transports: ['mcp'],
      expires_at: '2026-12-28T23:15:00Z',
      rate_limit_rpm: 20,
      concurrency_limit: 4,
      can_delegate: false,
    });
  });

  const minted = await mock.client.tokens.createSubstitute({
    name: 'triage-agent-session-4821',
    allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
    versionPins: { 'acme-billing': '1.0.0' },
    events: [],
    transports: ['mcp'],
    bindings: [
      {
        service: 'acme-billing',
        authName: 'acme_oauth',
        endUserRef: 'cust_42',
        resourceId: 'res_acct_7',
      },
    ],
    expiresIn: 900,
    rateLimitRpm: 20,
    concurrencyLimit: 4,
  });

  assert.deepEqual(JSON.parse(mock.requests[0]!.bodyText), {
    name: 'triage-agent-session-4821',
    allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
    version_pins: { 'acme-billing': '1.0.0' },
    events: [],
    transports: ['mcp'],
    bindings: [
      {
        service: 'acme-billing',
        auth_name: 'acme_oauth',
        end_user_ref: 'cust_42',
        resource_id: 'res_acct_7',
      },
    ],
    expires_in: 900,
    rate_limit_rpm: 20,
    concurrency_limit: 4,
  });

  assert.deepEqual(minted, {
    token: 'fused-sub-ephemeral-secret',
    tokenId: 'tok_sub_1',
    parentTokenId: 'tok_root_1',
    name: 'triage-agent-session-4821',
    allow: ['acme-billing:getInvoice', 'billing-ops:refundInvoice'],
    versionPins: { 'acme-billing': '1.0.0' },
    events: [],
    transports: ['mcp'],
    expiresAt: '2026-12-28T23:15:00Z',
    rateLimitRpm: 20,
    concurrencyLimit: 4,
    canDelegate: false,
  });

  // Absolute RFC 3339 expiresAt serializes cleanly to `expires_at` when expiresIn is omitted.
  await mock.client.tokens.createSubstitute({
    name: 'absolute-expiry-sub',
    allow: ['acme-billing:*'],
    expiresAt: '2026-12-29T00:00:00Z',
  });
  assert.deepEqual(JSON.parse(mock.requests[1]!.bodyText), {
    name: 'absolute-expiry-sub',
    allow: ['acme-billing:*'],
    expires_at: '2026-12-29T00:00:00Z',
  });

  // Depth-2 delegation attempts surface 403 token_delegation_forbidden without leaking raw error text.
  responseMode = 'forbidden';
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'depth-2-attempt',
      allow: ['acme-billing:getInvoice'],
    }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'token_delegation_forbidden' &&
      error.status === 403 &&
      error.retryable === false &&
      !error.message.includes('secret_hash_xyz'),
  );

  // Any anomalous server returning boolean true or non-boolean `can_delegate` fails closed.
  for (const anomalousMode of ['anomalous_true', 'anomalous_string', 'anomalous_number'] as const) {
    responseMode = anomalousMode;
    await assert.rejects(
      mock.client.tokens.createSubstitute({
        name: 'anomalous-check',
        allow: ['acme-billing:getInvoice'],
      }),
      error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_RESPONSE_INVALID',
    );
  }

  // Local sanity validation must fail before making any HTTP requests.
  const callsBeforeInvalid = mock.requests.length;
  await assert.rejects(
    mock.client.tokens.createSubstitute({ name: '   ', allow: ['acme-billing:getInvoice'] }),
    /substitute token name/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({ name: 'dead-token', allow: [], events: [] }),
    /at least one allowed operation or event/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'both-expiries',
      allow: ['acme-billing:getInvoice'],
      expiresIn: 60,
      expiresAt: '2026-12-29T00:00:00Z',
    }),
    /both expiresIn and expiresAt/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-expires-at',
      allow: ['acme-billing:getInvoice'],
      expiresAt: '2026-12-29',
    }),
    /expiresAt/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-pins-array',
      allow: ['acme-billing:getInvoice'],
      versionPins: ['1.0.0'] as unknown as Record<string, string>,
    }),
    /versionPins/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-pins-empty-version',
      allow: ['acme-billing:getInvoice'],
      versionPins: { 'acme-billing': '' },
    }),
    /versionPins/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-transport',
      allow: ['acme-billing:getInvoice'],
      transports: ['graphql' as 'runtime'],
    }),
    /transport/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'empty-binding',
      allow: ['acme-billing:getInvoice'],
      bindings: [{ service: 'acme-billing' }],
    }),
    /binding/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'zero-ttl',
      allow: ['acme-billing:getInvoice'],
      expiresIn: 0,
    }),
    /expiresIn/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'negative-rpm',
      allow: ['acme-billing:getInvoice'],
      rateLimitRpm: -1,
    }),
    /rateLimitRpm/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'float-concurrency',
      allow: ['acme-billing:getInvoice'],
      concurrencyLimit: 1.5,
    }),
    /concurrencyLimit/,
  );
  assert.equal(mock.requests.length, callsBeforeInvalid);
});

// Origin validation enforces HTTPS except for explicit loopback IPv4/IPv6 literals and rejects URL pollution.
test('validateEngineOrigin enforces TLS except loopback IPs and rejects polluted origins', () => {
  assert.equal(validateEngineOrigin('https://engine.example'), 'https://engine.example');
  assert.equal(validateEngineOrigin('https://engine.example/'), 'https://engine.example');
  assert.equal(validateEngineOrigin('https://engine.example:8443/'), 'https://engine.example:8443');
  assert.equal(validateEngineOrigin('http://127.0.0.1:28081'), 'http://127.0.0.1:28081');
  assert.equal(validateEngineOrigin('http://127.10.20.30:28081/'), 'http://127.10.20.30:28081');
  assert.equal(validateEngineOrigin('http://[::1]:28081'), 'http://[::1]:28081');
  assert.equal(validateEngineOrigin('http://[0:0:0:0:0:0:0:1]:28081/'), 'http://[::1]:28081');
  assert.equal(validateEngineOrigin('https://127.0.0.1:8443'), 'https://127.0.0.1:8443');

  const rejected = [
    '',
    'http://engine.example',
    'http://engine.example:28081',
    'http://localhost:28081',
    'http://127.0.0.1.evil.example:28081',
    'http://0.0.0.0:28081',
    'http://192.168.1.10:28081',
    'https://user:pass@engine.example',
    'https://token@engine.example',
    'https://@engine.example',
    'https://:@engine.example',
    'https://engine.example/v1',
    'https://engine.example/foo/..',
    'https://engine.example/./',
    'https://engine.example//',
    'https://engine.example?token=secret',
    'https://engine.example#fragment',
    ' https://engine.example',
    'https://engine.example ',
    'https://engine.example\\@evil.example',
    'grpc://127.0.0.1:50051',
    'javascript:alert(1)',
  ];
  for (const candidate of rejected) {
    assert.throws(() => validateEngineOrigin(candidate), `Expected origin to be rejected: ${candidate}`);
  }
});

// Redirect responses must fail closed without following Location or forwarding bearer tokens.
test('HTTP 3xx redirects are rejected without following or forwarding credentials', async t => {
  let redirectedHits = 0;
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    // Count if the client ever erroneously follows the redirect target.
    if (recorded.url === '/stolen') {
      redirectedHits++;
      sendJson(res, 200, { executionId: 'exec_bad', status: 'succeeded', output: {} });
      return;
    }
    res.writeHead(302, { Location: '/stolen' });
    res.end();
  });

  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'RUNTIME_REDIRECT_REJECTED' &&
      error.status === 302 &&
      error.retryable === false,
  );
  assert.equal(redirectedHits, 0);
});

// Response size bounds, JSON media checks, and malformed JSON bodies must fail closed.
test('maxResponseBytes and response media/JSON contracts fail closed', async t => {
  for (const mode of [
    'content-length',
    'chunked-stream',
    'non-json-media',
    'text-plus-json',
    'empty-app-plus-json',
    'invalid-json',
    'array-json',
  ] as const) {
    await t.test(mode, async t => {
      const mock = await startMockEngine(
        t,
        (_req, res) => {
          // Exercise each distinct malformed or oversized server response mode in isolation.
          if (mode === 'content-length') {
            const payload = JSON.stringify({ executionId: 'e1', status: 'succeeded', output: 'a'.repeat(500) });
            res.writeHead(200, {
              'Content-Type': 'application/json',
              'Content-Length': String(Buffer.byteLength(payload)),
            });
            res.end(payload);
            return;
          }
          // Stream chunked output without Content-Length to exercise incremental byte-cap cancellation.
          if (mode === 'chunked-stream') {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.write('{"executionId":"e1","status":"succeeded","output":"');
            res.write('b'.repeat(300));
            res.end('"}');
            return;
          }
          // Return an SSE content-type to verify declared non-JSON responses fail before parsing.
          if (mode === 'non-json-media') {
            res.writeHead(200, { 'Content-Type': 'text/event-stream' });
            res.end('data: {"executionId":"e1"}\n\n');
            return;
          }
          // Reject non-application `+json` media types such as `text/foo+json`.
          if (mode === 'text-plus-json') {
            res.writeHead(200, { 'Content-Type': 'text/foo+json' });
            res.end('{"executionId":"e1","status":"succeeded","output":{}}');
            return;
          }
          // Reject empty structured subtype `application/+json`.
          if (mode === 'empty-app-plus-json') {
            res.writeHead(200, { 'Content-Type': 'application/+json' });
            res.end('{"executionId":"e1","status":"succeeded","output":{}}');
            return;
          }
          // Return syntactically corrupt JSON to verify decode failures map to RUNTIME_RESPONSE_INVALID.
          if (mode === 'invalid-json') {
            res.writeHead(200, { 'Content-Type': 'application/json' });
            res.end('{broken-json');
            return;
          }
          sendJson(res, 200, ['not', 'an', 'object']);
        },
        { maxResponseBytes: 128 },
      );

      // Map each negative fixture mode to the deterministic fail-closed error code expected from the client.
      const expectedCode =
        mode === 'content-length' || mode === 'chunked-stream'
          ? 'RUNTIME_RESPONSE_TOO_LARGE'
          : mode === 'non-json-media' || mode === 'text-plus-json' || mode === 'empty-app-plus-json'
            ? 'RUNTIME_RESPONSE_NOT_JSON'
            : 'RUNTIME_RESPONSE_INVALID';

      await assert.rejects(
        mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }),
        error => error instanceof FusedRuntimeError && error.code === expectedCode && error.retryable === false,
      );
    });
  }

  // Valid `application/*+json` media types such as `application/problem+json` remain accepted.
  const structuredMock = await startMockEngine(t, (_req, res) => {
    res.writeHead(200, { 'Content-Type': 'application/vnd.fused+json; charset=utf-8' });
    res.end(JSON.stringify({ executionId: 'exec_vnd', status: 'succeeded', output: { ok: true } }));
  });
  const structuredRes = await structuredMock.client.call('acme-billing:getInvoice', { invoiceId: '1' });
  assert.equal(structuredRes.status, 'succeeded');
  assert.deepEqual(structuredRes.output, { ok: true });
});

// Timeout deadlines and caller AbortSignals must cancel requests both before headers and during body transfer.
test('timeoutMs and AbortSignal cancel pre-aborted, slow-header, and slow-body requests cleanly', async t => {
  let mode: 'hang-headers' | 'hang-body' = 'hang-headers';
  const mock = await startMockEngine(
    t,
    (_req, res) => {
      // Simulate either an unresponsive upstream or a stalled response stream after 200 headers.
      if (mode === 'hang-body') {
        res.writeHead(200, { 'Content-Type': 'application/json' });
        res.write('{"executionId":"exec_slow","status":"succeeded","output":');
        return;
      }
      // Deliberately hold headers open until the client times out or aborts.
    },
    { timeoutMs: 80 },
  );

  // Pre-aborted signals must reject immediately without hitting the Engine server.
  const preAborted = new AbortController();
  preAborted.abort();
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }, { signal: preAborted.signal }),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_CANCELLED' && error.retryable === false,
  );
  assert.equal(mock.requests.length, 0);

  // Client timeout must trigger RUNTIME_TIMEOUT when headers never arrive.
  mode = 'hang-headers';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'RUNTIME_TIMEOUT' &&
      error.status === 408 &&
      error.retryable === true,
  );

  // Per-request timeout must still fire when headers succeed immediately but the body stalls.
  mode = 'hang-body';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }, { timeoutMs: 60 }),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_TIMEOUT' && error.status === 408,
  );

  // In-flight caller cancellation must produce RUNTIME_CANCELLED rather than RUNTIME_TIMEOUT.
  mode = 'hang-headers';
  const controller = new AbortController();
  setTimeout(() => controller.abort(), 15);
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: 'inv_1' }, { timeoutMs: 5000, signal: controller.signal }),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_CANCELLED' && error.retryable === false,
  );
});

// Idempotency keys must auto-generate, preserve explicit keys, support opt-out, and never auto-retry socket drops.
test('idempotency key generation, preservation, opt-out, and zero auto-retry on ambiguous network failure', async t => {
  let dropNext = false;
  const mock = await startMockEngine(t, (req, res) => {
    // Destroy the TCP socket abruptly to simulate an ambiguous in-flight network failure.
    if (dropNext) {
      req.socket.destroy();
      return;
    }
    sendJson(res, 200, { executionId: 'exec_ok', status: 'succeeded', output: { ok: true } });
  });

  await mock.client.call('acme-billing:getInvoice', { invoiceId: '1' });
  await mock.client.call('acme-billing:getInvoice', { invoiceId: '2' });
  await mock.client.call('acme-billing:getInvoice', { invoiceId: '3' }, { idempotencyKey: 'custom-idem-3' });
  await mock.client.call('acme-billing:getInvoice', { invoiceId: '4' }, { idempotency: false });

  const uuidPattern = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i;
  const key0 = String(mock.requests[0]!.headers['idempotency-key'] ?? '');
  const key1 = String(mock.requests[1]!.headers['idempotency-key'] ?? '');
  assert.match(key0, uuidPattern);
  assert.match(key1, uuidPattern);
  assert.notEqual(key0, key1);
  assert.equal(mock.requests[2]!.headers['idempotency-key'], 'custom-idem-3');
  assert.equal(mock.requests[3]!.headers['idempotency-key'], undefined);

  // Reject contradictory idempotency: false + idempotencyKey and non-ASCII keys locally before dispatching.
  const beforeLocalReject = mock.requests.length;
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: '5' }, { idempotency: false, idempotencyKey: 'bad' }),
    /idempotencyKey/,
  );
  for (const badKey of ['key-café', 'key-🔑', 'key space', 'key\nline']) {
    await assert.rejects(
      mock.client.call('acme-billing:getInvoice', { invoiceId: '5' }, { idempotencyKey: badKey }),
      /idempotency key/,
    );
  }
  // Reject null, primitive, and array selector/pagination shapes cleanly instead of throwing TypeError.
  for (const badShape of [null, 'bad', 123, []]) {
    await assert.rejects(
      mock.client.call('acme-billing:getInvoice', { invoiceId: '5' }, { selector: badShape as never }),
      error => !(error instanceof TypeError) && /Invalid Fused selector/.test(String(error)),
    );
    await assert.rejects(
      mock.client.call('acme-billing:getInvoice', { invoiceId: '5' }, { pagination: badShape as never }),
      error => !(error instanceof TypeError) && /Invalid Fused pagination bound/.test(String(error)),
    );
  }
  assert.equal(mock.requests.length, beforeLocalReject);

  // Ambiguous network drop must fail after exactly one attempt with zero silent replay.
  const beforeDrop = mock.requests.length;
  dropNext = true;
  await assert.rejects(
    mock.client.call('billing-ops:refundInvoice', { invoiceId: 'inv_9', reason: 'dup' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'RUNTIME_NETWORK_ERROR' &&
      error.status === 0 &&
      error.retryable === true,
  );
  assert.equal(mock.requests.length, beforeDrop + 1);
});

// Sanitized error handling must hide upstream messages, secrets, HTML bodies, and unsafe error codes.
test('errors sanitize upstream messages, unsafe codes, failed receipts, and retryable classifications', async t => {
  let mode: 'http-secret' | 'http-unsafe-code' | 'http-html-502' | 'http-429' | 'failed-receipt' | 'succeeded-with-error' =
    'http-secret';
  const mock = await startMockEngine(t, (_req, res) => {
    // Emit each distinct failure payload class to confirm strict sanitization at the client boundary.
    if (mode === 'http-secret') {
      sendJson(res, 403, {
        error: {
          code: 'operation_not_allowed',
          message: 'Bearer secret_leak_abc allowlist=[acme-billing:createRefund]',
          executionId: 'exec_denied_1',
        },
      });
      return;
    }
    // Reject error codes containing spaces or secret text by falling back to HTTP_500.
    if (mode === 'http-unsafe-code') {
      sendJson(res, 500, {
        error: { code: 'provider failed with bearer=super_secret_token' },
      });
      return;
    }
    // Emit a non-JSON HTML gateway error page to verify raw HTML never leaks into error messages.
    if (mode === 'http-html-502') {
      res.writeHead(502, { 'Content-Type': 'text/html' });
      res.end('<html><body>Upstream secret_proxy_dump</body></html>');
      return;
    }
    // Emit a 429 response without an explicit retryable flag to verify default status retryability.
    if (mode === 'http-429') {
      sendJson(res, 429, { error: { code: 'rate_limit_exceeded' } });
      return;
    }
    // Emit a 200 OK failed execution receipt to verify embedded error sanitization and lineage preservation.
    if (mode === 'failed-receipt') {
      sendJson(res, 200, {
        executionId: 'exec_fail_9',
        status: 'failed',
        statusCode: 503,
        error: {
          code: 'provider_unavailable',
          message: 'RAW_PROVIDER_BODY_SECRET',
          retryable: true,
        },
      });
      return;
    }
    sendJson(res, 200, {
      executionId: 'exec_conflict_10',
      status: 'succeeded',
      output: { ok: true },
      error: { code: 'post_validation_failed' },
    });
  });

  mode = 'http-secret';
  await assert.rejects(
    mock.client.call('acme-billing:createRefund', { invoiceId: '1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'operation_not_allowed' &&
      error.status === 403 &&
      error.retryable === false &&
      error.executionId === 'exec_denied_1' &&
      !error.message.includes('secret_leak_abc') &&
      !error.message.includes('allowlist'),
  );

  mode = 'http-unsafe-code';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: '1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'HTTP_500' &&
      error.status === 500 &&
      !error.message.includes('super_secret_token'),
  );

  mode = 'http-html-502';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: '1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'HTTP_502' &&
      error.status === 502 &&
      error.retryable === true &&
      !error.message.includes('secret_proxy_dump'),
  );

  mode = 'http-429';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: '1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'rate_limit_exceeded' &&
      error.status === 429 &&
      error.retryable === true,
  );

  mode = 'failed-receipt';
  const failedReceipt = await mock.client.call('acme-billing:getInvoice', { invoiceId: '1' });
  assert.equal(failedReceipt.status, 'failed');
  assert.equal(failedReceipt.statusCode, 503);
  assert.equal(failedReceipt.executionId, 'exec_fail_9');
  assert.equal(failedReceipt.error.code, 'provider_unavailable');
  assert.equal(failedReceipt.error.retryable, true);

  // A receipt containing an error must never succeed even when status claims "succeeded".
  mode = 'succeeded-with-error';
  await assert.rejects(
    mock.client.call('acme-billing:getInvoice', { invoiceId: '1' }),
    error =>
      error instanceof FusedRuntimeError &&
      error.code === 'post_validation_failed' &&
      error.executionId === 'exec_conflict_10',
  );
});

// Client construction, fetch receiver safety, redirected flags, and non-streaming byte caps must fail closed.
test('createFused validates options, protects fetch this-binding, rejects redirected responses, and enforces byte caps', async t => {
  assert.throws(() => createFused({ engineUrl: 'http://remote.example', token: 'tok' }), /HTTPS/);
  assert.throws(() => createFused({ engineUrl: 'https://engine.example', token: '' }), /token/);
  assert.throws(() => createFused({ engineUrl: 'https://engine.example', token: 'tok\r\nEvil: 1' }), /token/);
  assert.throws(() => createFused({ engineUrl: 'https://engine.example', token: 'tok', timeoutMs: 0 }), /timeout/);
  assert.throws(
    () => createFused({ engineUrl: 'https://engine.example', token: 'tok', maxResponseBytes: 0 }),
    /response limit/,
  );

  // Supply a custom fetch stub with strict `this` inspection to verify internal config/token never leaks as `this`.
  const okBody = new TextEncoder().encode(
    JSON.stringify({ executionId: 'exec_custom_1', status: 'succeeded', output: { ok: true } }),
  );
  const bigBody = new TextEncoder().encode(
    JSON.stringify({ executionId: 'exec_custom_2', status: 'succeeded', output: 'z'.repeat(200) }),
  );
  let customMode: 'ok' | 'oversized' | 'redirected' = 'ok';
  let observedThis: unknown = Symbol('uncalled');
  /** Strict-this Fetch stub exercising detached invocation, redirected flag rejection, and non-streaming arrayBuffer cap. */
  async function customFetch(this: unknown): Promise<Response> {
    observedThis = this;
    // Fail loudly if the client ever binds internal config (which holds the bearer token) as `this`.
    if (this !== undefined) {
      throw new TypeError('Illegal invocation: unexpected fetch receiver');
    }
    // Switch between a valid small payload, an oversized payload, and a silently redirected response.
    const payload = customMode === 'oversized' ? bigBody : okBody;
    return {
      ok: true,
      status: 200,
      redirected: customMode === 'redirected',
      type: 'basic',
      headers: new Headers({ 'content-type': 'application/json' }),
      body: null,
      arrayBuffer: async () => payload.buffer.slice(payload.byteOffset, payload.byteOffset + payload.byteLength),
    } as unknown as Response;
  }

  const client = createFused({
    engineUrl: 'https://engine.example',
    token: 'fused-custom-fetch-token',
    maxResponseBytes: 128,
    fetch: customFetch as typeof fetch,
  });

  const customRes = await client.call('svc:ok', {});
  assert.equal(customRes.status, 'succeeded');
  assert.deepEqual(customRes.output, { ok: true });
  assert.equal(observedThis, undefined);

  customMode = 'oversized';
  await assert.rejects(
    client.call('svc:big', {}),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_RESPONSE_TOO_LARGE',
  );

  // Even when a custom fetch ignores `redirect: 'manual'` and returns 200 with `redirected: true`, fail closed.
  customMode = 'redirected';
  await assert.rejects(
    client.call('svc:redirected', {}),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_REDIRECT_REJECTED',
  );

  // Default globalThis.fetch must be invoked with `globalThis` as receiver so browsers/Edge never throw Illegal invocation.
  const originalGlobalFetch = globalThis.fetch;
  let globalReceiver: unknown = Symbol('uncalled');
  /** Emulate a browser Window/Worker fetch that throws TypeError unless `this === globalThis`. */
  async function strictGlobalFetch(this: unknown): Promise<Response> {
    globalReceiver = this;
    // Reject detached or config-bound receivers just like browser native `window.fetch`.
    if (this !== globalThis) {
      throw new TypeError('Illegal invocation');
    }
    return new Response(JSON.stringify({ executionId: 'exec_global_1', status: 'succeeded', output: { ok: 1 } }), {
      status: 200,
      headers: { 'Content-Type': 'application/json' },
    });
  }
  globalThis.fetch = strictGlobalFetch as typeof fetch;
  // Always restore globalThis.fetch even if an assertion fails.
  t.after(() => {
    globalThis.fetch = originalGlobalFetch;
  });

  const defaultFetchClient = createFused({
    engineUrl: 'https://engine.example',
    token: 'fused-default-global-fetch-token',
  });
  const defaultFetchRes = await defaultFetchClient.call('svc:ping', {});
  assert.equal(defaultFetchRes.status, 'succeeded');
  assert.deepEqual(defaultFetchRes.output, { ok: 1 });
  assert.equal(globalReceiver, globalThis);
});

// Verify in-band OAuth action_required receipts on call(), selector.returnUrl, and fused.connect.start/status.
test('in-band action_required receipts on call(), selector.returnUrl, and fused.connect helpers', async t => {
  let step: 'action_required' | 'action_required_unsafe_url' | 'connect_start' | 'connect_start_unsafe_url' | 'connect_status' =
    'action_required';
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    // Handle POST /v1/execute returning an action_required receipt with an in-band OAuth authorize_url.
    if (recorded.url === '/v1/execute') {
      if (step === 'action_required_unsafe_url') {
        sendJson(res, 200, {
          execution_id: 'exec_bad_url',
          status: 'action_required',
          action_required: {
            type: 'oauth_connect',
            reason: 'connection_required',
            service: 'github',
            authorize_url: 'javascript:alert(1)',
            expires_at: '2026-12-31T22:15:00Z',
          },
        });
        return;
      }
      sendJson(res, 200, {
        execution_id: 'exec_oauth_1',
        operation: 'github:listRepos',
        kind: 'service',
        status: 'action_required',
        status_code: 409,
        read_handle: 'fused-rh-abc123',
        action_required: {
          type: 'oauth_connect',
          reason: 'connection_required',
          service: 'github',
          auth_name: 'github_oauth',
          authorize_url: 'https://engine.example/connect/start?session=tok_1',
          expires_at: '2026-12-31T22:15:00Z',
        },
        error: {
          code: 'connection_required',
          message: 'End user must connect github before continuing.',
          retryable: true,
        },
      });
      return;
    }
    // Handle POST /v1/connect/sessions for explicit runtime connect flows.
    if (recorded.url === '/v1/connect/sessions') {
      if (step === 'connect_start_unsafe_url') {
        sendJson(res, 200, {
          service: 'github',
          authorize_url: 'data:text/html,evil',
          expires_at: '2026-12-31T22:15:00Z',
        });
        return;
      }
      sendJson(res, 200, {
        service: 'github',
        auth_name: 'github_oauth',
        authorize_url: 'https://engine.example/connect/start?session=tok_2',
        expires_at: '2026-12-31T22:20:00Z',
      });
      return;
    }
    // Handle GET /v1/connect/status for checking end-user connection readiness.
    if (recorded.url.startsWith('/v1/connect/status?')) {
      sendJson(res, 200, {
        service: 'github',
        end_user_ref: 'user_42',
        connected: true,
        status: 'connected',
        auth_name: 'github_oauth',
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  // call() returns the action_required receipt, readHandle, and sanitized error message while forwarding return_url.
  const receipt = await mock.client.call(
    'github:listRepos',
    {},
    {
      selector: {
        endUserRef: 'user_42',
        returnUrl: 'https://app.example/connected?tab=github',
      },
    },
  );
  assert.equal(receipt.status, 'action_required');
  assert.equal(receipt.statusCode, 409);
  assert.equal(receipt.readHandle, 'fused-rh-abc123');
  assert.deepEqual(receipt.actionRequired, {
    type: 'oauth_connect',
    reason: 'connection_required',
    service: 'github',
    authName: 'github_oauth',
    authorizeUrl: 'https://engine.example/connect/start?session=tok_1',
    expiresAt: '2026-12-31T22:15:00Z',
  });
  assert.deepEqual(receipt.error, {
    code: 'connection_required',
    message: 'End user must connect github before continuing.',
    retryable: true,
  });
  const executeBody = JSON.parse(mock.requests[0]!.bodyText);
  assert.deepEqual(executeBody.selector, {
    end_user_ref: 'user_42',
    return_url: 'https://app.example/connected?tab=github',
  });

  // Non-HTTP(S) authorize_url values in action_required fail closed.
  step = 'action_required_unsafe_url';
  await assert.rejects(
    mock.client.call('github:listRepos', {}, { selector: { endUserRef: 'user_42' } }),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_RESPONSE_INVALID',
  );

  // fused.connect.start posts snake_case fields and returns camelCase ConnectStartResponse.
  step = 'connect_start';
  const started = await mock.client.connect.start({
    service: 'github',
    endUserRef: 'user_42',
    authType: 'oauth2',
    authName: 'github_oauth',
    returnUrl: 'https://app.example/done',
    scopes: ['repo', 'read:user'],
    resourceInput: { tenant: 'acme' },
  });
  assert.deepEqual(started, {
    service: 'github',
    authName: 'github_oauth',
    authorizeUrl: 'https://engine.example/connect/start?session=tok_2',
    expiresAt: '2026-12-31T22:20:00Z',
  });
  const startReq = JSON.parse(mock.requests[2]!.bodyText);
  assert.deepEqual(startReq, {
    service: 'github',
    end_user_ref: 'user_42',
    auth_type: 'oauth2',
    auth_name: 'github_oauth',
    return_url: 'https://app.example/done',
    scopes: ['repo', 'read:user'],
    resource_input: { tenant: 'acme' },
  });

  // Non-HTTP(S) authorize_url values from /v1/connect/sessions fail closed.
  step = 'connect_start_unsafe_url';
  await assert.rejects(
    mock.client.connect.start({ service: 'github', endUserRef: 'user_42' }),
    error => error instanceof FusedRuntimeError && error.code === 'RUNTIME_RESPONSE_INVALID',
  );

  // fused.connect.status encodes query params and returns camelCase ConnectStatusResponse.
  step = 'connect_status';
  const connStatus = await mock.client.connect.status({
    service: 'github',
    endUserRef: 'user_42',
    authName: 'github_oauth',
  });
  assert.deepEqual(connStatus, {
    service: 'github',
    endUserRef: 'user_42',
    connected: true,
    status: 'connected',
    authName: 'github_oauth',
  });
  assert.equal(
    mock.requests[4]!.url,
    '/v1/connect/status?service=github&end_user_ref=user_42&auth_name=github_oauth',
  );
});

// Verify zero Node built-ins, zero gRPC dependencies, and clean package exports across both root and ./http entrypoints.
test('universal HTTP runtime modules contain zero node:* or @grpc/* imports and package.json has zero runtime dependencies', async () => {
  const pkg = JSON.parse(await readFile(new URL('../../package.json', import.meta.url), 'utf8')) as {
    exports: Record<string, { types?: string; import?: string } | string>;
    dependencies?: Record<string, string>;
  };
  assert.deepEqual(pkg.exports['.'], {
    types: './dist/src/index.d.ts',
    import: './dist/src/index.js',
  });
  assert.deepEqual(pkg.exports['./http'], {
    types: './dist/src/runtime.d.ts',
    import: './dist/src/runtime.js',
  });
  // Legacy gRPC protocol subpath must stay removed in clean-slate v1.
  assert.equal(pkg.exports['./protocol'], undefined);
  // Package must remain 100% zero-dependency at runtime (no @grpc/* or other runtime dependencies).
  assert.equal(pkg.dependencies, undefined);

  // Confirm the package root module exposes the universal HTTP client API and omits legacy gRPC exports.
  const rootExports = (await import('../src/index.js')) as Record<string, unknown>;
  assert.equal(typeof rootExports.createFused, 'function');
  assert.equal(typeof rootExports.FusedRuntimeError, 'function');
  assert.equal(typeof rootExports.validateEngineOrigin, 'function');
  assert.equal('EngineTransport' in rootExports, false);

  const files = [
    new URL('../../src/index.ts', import.meta.url),
    new URL('../../src/catalog-target.ts', import.meta.url),
    new URL('../../src/runtime.ts', import.meta.url),
    new URL('../../src/runtime-types.ts', import.meta.url),
    new URL('../src/index.js', import.meta.url),
    new URL('../src/index.d.ts', import.meta.url),
    new URL('../src/catalog-target.js', import.meta.url),
    new URL('../src/catalog-target.d.ts', import.meta.url),
    new URL('../src/runtime.js', import.meta.url),
    new URL('../src/runtime.d.ts', import.meta.url),
    new URL('../src/runtime-types.js', import.meta.url),
    new URL('../src/runtime-types.d.ts', import.meta.url),
  ];

  for (const fileUrl of files) {
    const content = await readFile(fileUrl, 'utf8');
    // Fail if any Node built-in specifier, gRPC package, Buffer, or process global leaks into the universal HTTP build.
    assert.doesNotMatch(content, /['"]node:[^'"]+['"]/);
    assert.doesNotMatch(content, /['"]@grpc\/[^'"]+['"]/);
    assert.doesNotMatch(content, /\bBuffer\b/);
    assert.doesNotMatch(content, /\bprocess\./);
  }
});

// Verify surface-qualified `/mcp` and `/a2a` operations across `call()`, `tokens.createSubstitute()`, and `connect`.
test('call(), createSubstitute(), and connect validate surface-qualified MCP and A2A targets fail-closed', async t => {
  const mock = await startMockEngine(t, (_req, res, recorded) => {
    // Serve synthetic completed execution receipts for concrete surface-qualified operations.
    if (recorded.url === '/v1/execute') {
      const body = JSON.parse(recorded.bodyText) as { operation: string };
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          executionId: 'exec_surface_1',
          operation: body.operation,
          status: 'completed',
          output: { ok: true, op: body.operation },
        }),
      );
      return;
    }
    // Serve substitute token derivation responses echoing validated allowlists and base version_pins.
    if (recorded.url === '/v1/tokens/substitute') {
      const body = JSON.parse(recorded.bodyText) as {
        name: string;
        allow?: string[];
        version_pins?: Record<string, string>;
      };
      res.writeHead(200, { 'Content-Type': 'application/json' });
      res.end(
        JSON.stringify({
          token: 'fused-sub-surface',
          token_id: 'tok_sub_surface',
          parent_token_id: 'tok_parent_1',
          name: body.name,
          allow: body.allow,
          version_pins: body.version_pins,
          can_delegate: false,
        }),
      );
      return;
    }
    res.writeHead(404, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify({ error: { code: 'not_found' } }));
  });

  // Concrete MCP and A2A calls (plain and provider-scoped) serialize cleanly onto POST /v1/execute.
  for (const op of [
    'github-mcp/mcp:get_me',
    '@local/stripe/mcp:get_stripe_account_info',
    'dispute-agent/a2a:sendMessage',
    '@org/dispute-agent/a2a:getTask',
  ]) {
    const receipt = await mock.client.call(op, {});
    assert.equal(receipt.status, 'completed');
    assert.deepEqual(receipt.output, { ok: true, op });
  }

  // Concrete `call()` must reject wildcards, unknown surfaces, and inline version pins before hitting the wire.
  const callsBeforeInvalid = mock.requests.length;
  for (const badCallOp of [
    'github-mcp/mcp:*',
    'dispute-agent/a2a:*',
    'github-mcp:*',
    'github-mcp/foo:get_me',
    '@local/stripe/foo:bar',
    'stripe/mcp@1.0.0:tool',
    'stripe/mcp/extra:tool',
  ]) {
    await assert.rejects(mock.client.call(badCallOp, {}), /Invalid Fused operation/);
  }
  assert.equal(mock.requests.length, callsBeforeInvalid);

  // `tokens.createSubstitute()` admits surface-qualified ops & wildcards while pinning base service targets.
  const sub = await mock.client.tokens.createSubstitute({
    name: 'mcp-a2a-sub',
    allow: ['github-mcp/mcp:*', '@local/stripe/mcp:get_stripe_account_info', 'dispute-agent/a2a:sendMessage'],
    versionPins: { 'github-mcp': '1', '@local/stripe': '1.0.0' },
    bindings: [{ service: '@local/stripe', endUserRef: 'user_1' }],
  });
  assert.deepEqual(sub.allow, [
    'github-mcp/mcp:*',
    '@local/stripe/mcp:get_stripe_account_info',
    'dispute-agent/a2a:sendMessage',
  ]);
  assert.deepEqual(sub.versionPins, { 'github-mcp': '1', '@local/stripe': '1.0.0' });

  // `createSubstitute()` and `connect` reject unknown surfaces and surface-qualified versionPins/bindings/service keys.
  const reqsBeforeBadSub = mock.requests.length;
  await assert.rejects(
    mock.client.tokens.createSubstitute({ name: 'bad-surf', allow: ['stripe/foo:bar'] }),
    /Invalid Fused allow operation/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-pin-surf',
      allow: ['stripe/mcp:get_me'],
      versionPins: { 'stripe/mcp': '1.0.0' },
    }),
    /Invalid Fused versionPins target/,
  );
  await assert.rejects(
    mock.client.tokens.createSubstitute({
      name: 'bad-bind-surf',
      allow: ['stripe/mcp:get_me'],
      bindings: [{ service: 'stripe/mcp', endUserRef: 'user_1' }],
    }),
    /Invalid Fused binding service/,
  );
  await assert.rejects(
    mock.client.connect.start({ service: 'stripe/mcp', endUserRef: 'user_1' }),
    /Invalid Fused connect service/,
  );
  await assert.rejects(
    mock.client.connect.status({ service: 'stripe/a2a', endUserRef: 'user_1' }),
    /Invalid Fused connect service/,
  );
  assert.equal(mock.requests.length, reqsBeforeBadSub);
});
