import test from 'node:test';
import assert from 'node:assert/strict';
import http from 'node:http';
import { chmodSync, mkdtempSync, rmSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import {
  awsWebIdentity,
  cliDevAuth,
  createFused,
  custom,
  FusedRuntimeError,
  gcpMetadata,
  githubActions,
  k8sServiceAccount,
  oidc,
  type FusedRuntimeOptions,
} from '../src/index.js';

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

/** Read the full UTF-8 body of an incoming mock HTTP request. */
async function readRequestBody(req: http.IncomingMessage): Promise<string> {
  const chunks: Buffer[] = [];
  for await (const chunk of req) {
    // Normalize string or Buffer chunks emitted by IncomingMessage.
    chunks.push(typeof chunk === 'string' ? Buffer.from(chunk) : chunk);
  }
  return Buffer.concat(chunks).toString('utf8');
}

/** Write a JSON HTTP response from a mock Engine handler. */
function sendJson(res: http.ServerResponse, status: number, payload: unknown): void {
  res.writeHead(status, { 'Content-Type': 'application/json; charset=utf-8' });
  res.end(JSON.stringify(payload));
}

/** Start an isolated loopback HTTP Engine mock server and register deterministic cleanup. */
async function startMockServer(t: test.TestContext, handler: MockHandler) {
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
      // Prevent hanging sockets when a mock assertion fails.
      if (!res.headersSent) {
        res.statusCode = 500;
        res.end();
      }
    }
  });

  const port = await new Promise<number>((resolve, reject) => {
    server.once('error', reject);
    server.listen(0, '127.0.0.1', () => {
      const address = server.address();
      // Confirm Node returned a structured AddressInfo before constructing the origin URL.
      if (!address || typeof address === 'string') {
        reject(new Error('Failed to bind ephemeral loopback port'));
        return;
      }
      resolve(address.port);
    });
  });

  t.after(async () => {
    server.closeAllConnections();
    await new Promise<void>(resolve => server.close(() => resolve()));
  });

  return { origin: `http://127.0.0.1:${port}`, requests, server };
}

/** Build a standard RFC 8693 / Fused JSON token exchange response envelope. */
function makeExchangeResponse(token: string, expiresIn = 300, extra: Record<string, unknown> = {}) {
  return {
    access_token: token,
    issued_token_type: 'urn:fused:params:oauth:token-type:execution_token',
    token_type: 'Bearer',
    expires_in: expiresIn,
    expires_at: '2026-12-29T05:00:00Z',
    scope: 'acme-billing:getInvoice',
    token_id: 'tok_minted_1',
    grant_id: 'grant_1',
    grant_rev: 4,
    principal_id: 'prn_1',
    can_delegate: false,
    ...extra,
  };
}

/** Temporarily override environment variables and restore them automatically on test teardown. */
function patchEnv(t: test.TestContext, updates: Record<string, string | undefined>): void {
  const previous: Record<string, string | undefined> = {};
  for (const [key, value] of Object.entries(updates)) {
    previous[key] = process.env[key];
    // Delete unset keys rather than assigning the literal string "undefined".
    if (value === undefined) {
      delete process.env[key];
    } else {
      process.env[key] = value;
    }
  }
  t.after(() => {
    for (const [key, oldValue] of Object.entries(previous)) {
      if (oldValue === undefined) {
        delete process.env[key];
      } else {
        process.env[key] = oldValue;
      }
    }
  });
}

// Mutual exclusion between static `token` and dynamic `auth`, plus upfront OIDC config validation.
test('createFused enforces mutual exclusion between token and auth and validates OIDC options', () => {
  const provider = oidc({ grant: 'checkout-backend', assertion: custom(() => 'eyJ.sub.jwt') });

  // Reject supplying both token and auth simultaneously.
  assert.throws(
    () =>
      createFused({
        engineUrl: 'https://engine.example',
        token: 'fused-tok-static',
        auth: provider,
      }),
    /both token and auth/,
  );

  // Reject supplying neither token nor auth.
  assert.throws(
    () =>
      createFused({
        engineUrl: 'https://engine.example',
      } as FusedRuntimeOptions),
    /token or auth/,
  );

  // Reject malformed OIDC configs synchronously before any network traffic.
  assert.throws(() => oidc({ grant: '' }), /grant/);
  assert.throws(() => oidc({ grant: 'bad grant' }), /grant/);
  assert.throws(() => oidc({ grant: 'ok', audience: 'bad aud' }), /audience/);
  assert.throws(() => oidc({ grant: 'ok', actorToken: 'bad\r\ntoken' }), /actorToken/);
  assert.throws(() => oidc({ grant: 'ok', narrow: { expiresIn: 0 } }), /expiresIn/);
  assert.throws(() => oidc({ grant: 'ok', narrow: { transports: [] } }), /transports/);
  assert.throws(() => cliDevAuth({ grant: '--inject' }), /grant/);
  assert.throws(() => cliDevAuth({ grant: 'ok', binaryPath: '-evil' }), /binaryPath/);

  // Fail closed at bind time when cliDevAuth is combined with narrow or actorToken rather than silently dropping them.
  assert.throws(
    () =>
      createFused({
        engineUrl: 'http://127.0.0.1:28081',
        auth: oidc({
          grant: 'checkout-backend',
          assertion: cliDevAuth(),
          narrow: { allow: ['acme-billing:getInvoice'] },
        }),
      }),
    /narrow or actorToken/,
  );
  assert.throws(
    () =>
      createFused({
        engineUrl: 'http://127.0.0.1:28081',
        auth: oidc({
          grant: 'checkout-backend',
          assertion: cliDevAuth(),
          actorToken: 'eyJ.end-user.sig',
        }),
      }),
    /narrow or actorToken/,
  );

  // Reject cliDevAuth on non-loopback HTTPS origins unless FUSED_ALLOW_CLI_DEV_AUTH=1 is set.
  assert.throws(
    () =>
      createFused({
        engineUrl: 'https://engine.example',
        auth: cliDevAuth({ grant: 'checkout-backend' }),
      }),
    /FUSED_ALLOW_CLI_DEV_AUTH/,
  );
  assert.throws(
    () =>
      createFused({
        engineUrl: 'https://engine.example',
        auth: oidc({ grant: 'checkout-backend', assertion: cliDevAuth() }),
      }),
    /FUSED_ALLOW_CLI_DEV_AUTH/,
  );
});

// Wire contract: exact JSON exchange body, field omission, default/override audience, and secret redaction.
test('oidc exchanges workload assertion with exact JSON wire contract and redacts all credentials', async t => {
  const observedAudiences: string[] = [];
  const exchangeBodies: Record<string, unknown>[] = [];

  const mock = await startMockServer(t, (_req, res, recorded) => {
    // Handle POST /v1/tokens/exchange and record exact payload keys.
    if (recorded.method === 'POST' && recorded.url === '/v1/tokens/exchange') {
      assert.equal(recorded.headers.authorization, undefined);
      assert.equal(recorded.headers['content-type'], 'application/json');
      const body = JSON.parse(recorded.bodyText) as Record<string, unknown>;
      exchangeBodies.push(body);
      sendJson(res, 200, makeExchangeResponse('eyJ.minted-secret-token.sig', 300));
      return;
    }
    if (recorded.method === 'POST' && recorded.url === '/v1/execute') {
      assert.equal(recorded.headers.authorization, 'Bearer eyJ.minted-secret-token.sig');
      sendJson(res, 200, { executionId: 'exec_1', status: 'succeeded', output: { ok: true } });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  // 1. Un-narrowed Grant exchange must omit every optional narrowing key and default audience to normalized origin.
  const simpleAuth = oidc({
    grant: 'checkout-backend',
    assertion: custom(({ audience }) => {
      observedAudiences.push(audience);
      return 'eyJ.workload-assertion-secret.sig';
    }),
  });
  const simpleClient = createFused({ engineUrl: `${mock.origin}/`, auth: simpleAuth });
  const simpleRes = await simpleClient.call('acme-billing:getInvoice', { id: '1' });
  assert.equal(simpleRes.status, 'succeeded');
  assert.deepEqual(simpleRes.output, { ok: true });
  assert.equal(observedAudiences[0], mock.origin);
  assert.deepEqual(exchangeBodies[0], {
    grant: 'checkout-backend',
    subject_token: 'eyJ.workload-assertion-secret.sig',
  });

  // Verify zero secret leakage on provider or client inspection/JSON serialization.
  const serialized = `${JSON.stringify(simpleAuth)} ${JSON.stringify(simpleClient)}`;
  assert.equal(serialized.includes('eyJ.minted-secret-token.sig'), false);
  assert.equal(serialized.includes('eyJ.workload-assertion-secret.sig'), false);
  assert.equal('token' in simpleClient, false);

  // 2. Narrowed Grant exchange with dynamic actorToken and explicit audience override.
  const narrowedAuth = oidc({
    grant: 'support-triage-agent',
    audience: 'api://fused-custom-aud',
    assertion: custom(({ audience }) => {
      observedAudiences.push(audience);
      return 'eyJ.workload-2.sig';
    }),
    actorToken: async () => 'eyJ.end-user-actor-secret.sig',
    narrow: {
      name: 'triage-session-1',
      allow: ['acme-billing:getInvoice'],
      versionPins: { 'acme-billing': '1.0.0' },
      events: [],
      transports: ['runtime'],
      bindings: [{ service: 'acme-billing', authName: 'acme_oauth', resourceId: 'res_1' }],
      expiresIn: 180,
      rateLimitRpm: 20,
      concurrencyLimit: 4,
    },
  });
  const narrowedClient = createFused({ engineUrl: mock.origin, auth: narrowedAuth });
  const narrowedRes = await narrowedClient.call('acme-billing:getInvoice', { id: '2' });
  assert.equal(narrowedRes.status, 'succeeded');
  assert.deepEqual(narrowedRes.output, { ok: true });
  assert.equal(observedAudiences[1], 'api://fused-custom-aud');
  assert.deepEqual(exchangeBodies[1], {
    grant: 'support-triage-agent',
    subject_token: 'eyJ.workload-2.sig',
    actor_token: 'eyJ.end-user-actor-secret.sig',
    name: 'triage-session-1',
    allow: ['acme-billing:getInvoice'],
    version_pins: { 'acme-billing': '1.0.0' },
    events: [],
    transports: ['runtime'],
    bindings: [{ service: 'acme-billing', auth_name: 'acme_oauth', resource_id: 'res_1' }],
    expires_in: 180,
    rate_limit_rpm: 20,
    concurrency_limit: 4,
  });
  assert.equal(JSON.stringify(narrowedAuth).includes('eyJ.end-user-actor-secret.sig'), false);
});

// Singleflight coalescing: 100 concurrent calls on cold start must trigger strictly 1 assertion + 1 exchange.
test('100 concurrent calls coalesce onto a single assertion and single token exchange', async t => {
  let assertionCalls = 0;
  let exchangeCalls = 0;

  const mock = await startMockServer(t, async (_req, res, recorded) => {
    if (recorded.url === '/v1/tokens/exchange') {
      exchangeCalls += 1;
      // Add slight async delay so all 100 concurrent callers overlap on cold start.
      await new Promise(resolve => setTimeout(resolve, 25));
      sendJson(res, 200, makeExchangeResponse('eyJ.coalesced-token.sig', 300));
      return;
    }
    if (recorded.url === '/v1/execute') {
      assert.equal(recorded.headers.authorization, 'Bearer eyJ.coalesced-token.sig');
      sendJson(res, 200, { executionId: 'exec_sf', status: 'succeeded', output: { ok: true } });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  const client = createFused({
    engineUrl: mock.origin,
    auth: oidc({
      grant: 'checkout-backend',
      assertion: custom(async () => {
        assertionCalls += 1;
        await new Promise(resolve => setTimeout(resolve, 15));
        return 'eyJ.sf-assertion.sig';
      }),
    }),
  });

  const results = await Promise.all(
    Array.from({ length: 100 }, (_, idx) => client.call<{ ok: boolean }>('acme:ping', { idx })),
  );
  assert.equal(results.length, 100);
  assert.equal(assertionCalls, 1);
  assert.equal(exchangeCalls, 1);
});

// Proactive background refresh inside [hardFloor, refreshLead] and blocking refresh <= hardFloor.
test('proactive refresh returns cached token immediately in lead window and blocks at hard floor', async t => {
  let fakeNowMs = 1_000_000;
  const originalNow = performance.now.bind(performance);
  performance.now = () => fakeNowMs;
  t.after(() => {
    performance.now = originalNow;
  });

  let exchangeCount = 0;
  let releaseSecondExchange: (() => void) | undefined;
  let secondExchangeStarted = false;

  const mock = await startMockServer(t, async (_req, res, recorded) => {
    if (recorded.url === '/v1/tokens/exchange') {
      exchangeCount += 1;
      // Hold exchange #2 open until the test verifies the proactive caller returned immediately.
      if (exchangeCount === 2) {
        secondExchangeStarted = true;
        await new Promise<void>(resolve => {
          releaseSecondExchange = resolve;
        });
      }
      sendJson(res, 200, makeExchangeResponse(`eyJ.tok-${exchangeCount}.sig`, 300));
      return;
    }
    if (recorded.url === '/v1/execute') {
      sendJson(res, 200, {
        executionId: 'exec_ref',
        status: 'succeeded',
        output: { auth: recorded.headers.authorization },
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  const client = createFused({
    engineUrl: mock.origin,
    auth: oidc({ grant: 'checkout-backend', assertion: custom(() => 'eyJ.assert.sig') }),
  });

  // Cold start: ttl=300s => refreshLead=60s, hardFloor=10s.
  const r1 = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(r1.status, 'succeeded');
  assert.equal(r1.output.auth, 'Bearer eyJ.tok-1.sig');
  assert.equal(exchangeCount, 1);

  // Remaining = 100s (> 60s refreshLead): returns cached token with zero exchanges.
  fakeNowMs += 200_000;
  const r2 = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(r2.status, 'succeeded');
  assert.equal(r2.output.auth, 'Bearer eyJ.tok-1.sig');
  assert.equal(exchangeCount, 1);

  // Remaining = 30s (10s < 30s <= 60s): returns tok-1 immediately while kicking off background exchange #2!
  fakeNowMs += 70_000;
  const r3 = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(r3.status, 'succeeded');
  assert.equal(r3.output.auth, 'Bearer eyJ.tok-1.sig');
  // Yield briefly so the background refresh HTTP request reaches the mock server.
  for (let i = 0; i < 20 && !secondExchangeStarted; i++) {
    await new Promise(resolve => setTimeout(resolve, 10));
  }
  assert.equal(secondExchangeStarted, true);
  assert.equal(exchangeCount, 2);

  // Release background refresh #2 and verify subsequent calls seamlessly use tok-2.
  releaseSecondExchange?.();
  await new Promise(resolve => setTimeout(resolve, 25));
  const r4 = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(r4.status, 'succeeded');
  assert.equal(r4.output.auth, 'Bearer eyJ.tok-2.sig');
  assert.equal(exchangeCount, 2);

  // Advance past hardFloor (remaining = 5s <= 10s): must block and await exchange #3 synchronously.
  fakeNowMs += 295_000;
  const r5 = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(r5.status, 'succeeded');
  assert.equal(r5.output.auth, 'Bearer eyJ.tok-3.sig');
  assert.equal(exchangeCount, 3);
});

// Bounded 1x 401 recovery across call, catalog, executions.get, executions.rerun, streamEvents, and no retry on static token.
test('dynamic auth performs bounded 1x 401 recovery across runtime endpoints while static token never retries', async t => {
  let exchangeCount = 0;
  let activeToken = '';
  let forceAll401 = false;
  let runtimeAttempts = 0;

  const mock = await startMockServer(t, (_req, res, recorded) => {
    if (recorded.url === '/v1/tokens/exchange') {
      exchangeCount += 1;
      activeToken = `eyJ.rev-${exchangeCount}.sig`;
      sendJson(res, 200, makeExchangeResponse(activeToken, 300));
      return;
    }
    runtimeAttempts += 1;
    // Reject requests carrying revoked tokens or when testing persistent 401 exhaustion.
    if (forceAll401 || recorded.headers.authorization !== `Bearer ${activeToken}`) {
      sendJson(res, 401, { error: { code: 'invalid_execution_token' } });
      return;
    }
    if (recorded.url === '/v1/execute') {
      sendJson(res, 200, {
        executionId: 'exec_401',
        status: 'succeeded',
        output: { idem: recorded.headers['idempotency-key'] },
      });
      return;
    }
    if (recorded.url === '/v1/catalog') {
      sendJson(res, 200, { operations: [], events: [] });
      return;
    }
    if (recorded.url === '/v1/executions/exec_401') {
      sendJson(res, 200, { executionId: 'exec_401', status: 'succeeded', output: { ok: true } });
      return;
    }
    if (recorded.url === '/v1/executions/exec_401/rerun') {
      sendJson(res, 200, { executionId: 'exec_401', status: 'succeeded', attempt: 2 });
      return;
    }
    if (recorded.url.startsWith('/v1/events/stream')) {
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write(': connected\n\n');
      res.write('id: ev_1\nevent: invoice.paid\ndata: {"id":"inv_1"}\n\n');
      res.end();
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  const client = createFused({
    engineUrl: mock.origin,
    auth: oidc({ grant: 'checkout-backend', assertion: custom(() => 'eyJ.assert.sig') }),
  });

  // Warm cache with rev-1.
  await client.catalog();
  assert.equal(exchangeCount, 1);

  // Simulate Grant revocation on Engine so rev-1 now triggers 401 on POST /v1/execute.
  activeToken = 'eyJ.stale-server-state.sig';
  const execRes = await client.call<{ idem: string }>('acme:ping', {}, { idempotencyKey: 'idem-401-keep' });
  assert.equal(execRes.status, 'succeeded');
  assert.equal(execRes.output.idem, 'idem-401-keep');
  assert.equal(exchangeCount, 2);

  // Simulate 401 recovery on GET /v1/catalog, GET /v1/executions/{id}, POST /rerun, and GET /v1/events/stream.
  activeToken = 'eyJ.revoked-2.sig';
  await client.catalog();
  assert.equal(exchangeCount, 3);

  activeToken = 'eyJ.revoked-3.sig';
  const fetched = await client.executions.get('exec_401');
  assert.equal(fetched.executionId, 'exec_401');
  assert.equal(exchangeCount, 4);

  activeToken = 'eyJ.revoked-4.sig';
  const rerun = await client.executions.rerun('exec_401');
  assert.equal(rerun.attempt, 2);
  assert.equal(exchangeCount, 5);

  activeToken = 'eyJ.revoked-5.sig';
  const streamed = [];
  for await (const ev of client.streamEvents({ events: ['acme:invoice.paid'], lastEventId: 'ev_0' })) {
    streamed.push(ev);
  }
  assert.deepEqual(streamed, [{ id: 'ev_1', event: 'invoice.paid', data: '{"id":"inv_1"}' }]);
  assert.equal(exchangeCount, 6);

  // Persistent 401 must stop strictly after 1 retry (2 HTTP attempts total) and fail with sanitized 401 error.
  forceAll401 = true;
  const attemptsBefore = runtimeAttempts;
  const exchangesBefore = exchangeCount;
  await assert.rejects(
    client.call('acme:ping', {}),
    err => err instanceof FusedRuntimeError && err.status === 401 && err.code === 'invalid_execution_token',
  );
  assert.equal(runtimeAttempts - attemptsBefore, 2);
  assert.equal(exchangeCount - exchangesBefore, 1);

  // Static token client MUST NOT retry on 401 (strictly 1 HTTP attempt).
  const staticAttemptsBefore = runtimeAttempts;
  const staticClient = createFused({ engineUrl: mock.origin, token: 'fused-tok-static-only' });
  await assert.rejects(
    staticClient.call('acme:ping', {}),
    err => err instanceof FusedRuntimeError && err.status === 401,
  );
  assert.equal(runtimeAttempts - staticAttemptsBefore, 1);
});

// One-off `fused.auth.mint(...)` narrows independently without mutating the client's cached token.
test('fused.auth.mint mints a one-off narrowed token without mutating the cached client token', async t => {
  let exchangeNum = 0;
  const exchangePayloads: Record<string, unknown>[] = [];

  const mock = await startMockServer(t, (_req, res, recorded) => {
    if (recorded.url === '/v1/tokens/exchange') {
      exchangeNum += 1;
      const body = JSON.parse(recorded.bodyText) as Record<string, unknown>;
      exchangePayloads.push(body);
      sendJson(
        res,
        200,
        makeExchangeResponse(`eyJ.tok-${exchangeNum}.sig`, 300, {
          scope: Array.isArray(body.allow) ? body.allow.join(' ') : 'full-grant',
          token_id: `tok_id_${exchangeNum}`,
        }),
      );
      return;
    }
    if (recorded.url === '/v1/execute') {
      sendJson(res, 200, {
        executionId: 'exec_mint',
        status: 'succeeded',
        output: { auth: recorded.headers.authorization },
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  const client = createFused({
    engineUrl: mock.origin,
    auth: oidc({ grant: 'support-triage-agent', assertion: custom(() => 'eyJ.wk-assert.sig') }),
  });

  const firstCall = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(firstCall.status, 'succeeded');
  assert.equal(firstCall.output.auth, 'Bearer eyJ.tok-1.sig');

  // Mint a narrowed MCP token with an end-user actorToken.
  const mcpCred = await client.auth.mint({
    allow: ['acme-billing:getInvoice'],
    transports: ['mcp'],
    actorToken: 'eyJ.user-42.sig',
    expiresIn: 120,
    rateLimitRpm: 15,
  });
  assert.equal(mcpCred.accessToken, 'eyJ.tok-2.sig');
  assert.equal(mcpCred.tokenId, 'tok_id_2');
  assert.equal(mcpCred.expiresIn, 300);
  assert.equal(mcpCred.grantRev, 4);
  assert.equal(mcpCred.canDelegate, false);
  assert.deepEqual(exchangePayloads[1], {
    grant: 'support-triage-agent',
    subject_token: 'eyJ.wk-assert.sig',
    actor_token: 'eyJ.user-42.sig',
    allow: ['acme-billing:getInvoice'],
    transports: ['mcp'],
    expires_in: 120,
    rate_limit_rpm: 15,
  });

  // Client's own cached token MUST remain eyJ.tok-1.sig (unmutated by one-off mint).
  const secondCall = await client.call<{ auth: string }>('acme:ping', {});
  assert.equal(secondCall.status, 'succeeded');
  assert.equal(secondCall.output.auth, 'Bearer eyJ.tok-1.sig');

  // Static token client rejects fused.auth.mint cleanly.
  const staticClient = createFused({ engineUrl: mock.origin, token: 'fused-tok-static' });
  await assert.rejects(
    staticClient.auth.mint({ allow: ['acme:ping'] }),
    err => err instanceof FusedRuntimeError && err.code === 'AUTH_MINT_UNSUPPORTED',
  );
});

// Built-in assertion adapters: k8sServiceAccount, awsWebIdentity, githubActions, gcpMetadata, custom cancellation.
test('built-in assertion adapters enforce fresh reads, HTTPS/no-redirect, hardcoded metadata IP, and bounds', async t => {
  const dir = mkdtempSync(join(tmpdir(), 'fused-oidc-adapters-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));

  // 1. k8sServiceAccount re-reads rotated token files fresh and rejects invalid bytes.
  const k8sPath = join(dir, 'k8s-token');
  writeFileSync(k8sPath, 'eyJ.k8s-v1.sig\n', 'utf8');
  const k8s = k8sServiceAccount({ path: k8sPath });
  assert.equal(await k8s.getAssertion({ audience: 'https://engine.example' }), 'eyJ.k8s-v1.sig');
  writeFileSync(k8sPath, 'eyJ.k8s-v2.sig\r\n', 'utf8');
  assert.equal(await k8s.getAssertion({ audience: 'https://engine.example' }), 'eyJ.k8s-v2.sig');

  writeFileSync(k8sPath, 'a'.repeat(8193), 'utf8');
  await assert.rejects(async () => k8s.getAssertion({ audience: 'https://engine.example' }), /Invalid Fused OIDC assertion/);

  writeFileSync(k8sPath, 'bad token with space', 'utf8');
  await assert.rejects(async () => k8s.getAssertion({ audience: 'https://engine.example' }), /Invalid Fused OIDC assertion/);

  // 2. awsWebIdentity reads AWS_WEB_IDENTITY_TOKEN_FILE fresh on every call.
  const awsPath = join(dir, 'aws-token');
  writeFileSync(awsPath, 'eyJ.aws-v1.sig\n', 'utf8');
  patchEnv(t, { AWS_WEB_IDENTITY_TOKEN_FILE: awsPath });
  const aws = awsWebIdentity();
  assert.equal(await aws.getAssertion({ audience: 'https://engine.example' }), 'eyJ.aws-v1.sig');
  writeFileSync(awsPath, 'eyJ.aws-v2.sig', 'utf8');
  assert.equal(await aws.getAssertion({ audience: 'https://engine.example' }), 'eyJ.aws-v2.sig');

  // 3. githubActions validates HTTPS, preserves query params, blocks redirects, and caps 32 KiB.
  let observedGhUrl = '';
  let observedGhAuth = '';
  let observedGhRedirect = '';
  const ghOk = githubActions({
    requestUrl: 'https://token.actions.githubusercontent.com/id?api-version=2.0',
    requestToken: 'gh-req-secret',
    fetch: (async (input, init) => {
      observedGhUrl = String(input);
      observedGhAuth = (init?.headers as Record<string, string>)?.Authorization ?? '';
      observedGhRedirect = init?.redirect ?? '';
      return new Response(JSON.stringify({ value: 'eyJ.gh-jwt.sig' }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      });
    }) as typeof fetch,
  });
  assert.equal(await ghOk.getAssertion({ audience: 'https://engine.example' }), 'eyJ.gh-jwt.sig');
  assert.equal(observedGhUrl, 'https://token.actions.githubusercontent.com/id?api-version=2.0&audience=https%3A%2F%2Fengine.example');
  assert.equal(observedGhAuth, 'Bearer gh-req-secret');
  assert.equal(observedGhRedirect, 'error');

  // Reject plaintext HTTP GitHub Actions URL.
  const ghHttp = githubActions({
    requestUrl: 'http://token.actions.githubusercontent.com/id',
    requestToken: 'gh-req-secret',
  });
  await assert.rejects(async () => ghHttp.getAssertion({ audience: 'https://engine.example' }), /HTTPS/);

  // Reject oversized (>32 KiB) GitHub Actions response.
  const ghHuge = githubActions({
    requestUrl: 'https://token.actions.githubusercontent.com/id',
    requestToken: 'gh-req-secret',
    fetch: (async () =>
      new Response(JSON.stringify({ value: 'x'.repeat(33 * 1024) }), { status: 200 })) as typeof fetch,
  });
  await assert.rejects(async () => ghHuge.getAssertion({ audience: 'https://engine.example' }), /maximum size/);

  // 4. gcpMetadata uses hardcoded link-local URL with Metadata-Flavor: Google and blocks redirects.
  let observedGcpUrl = '';
  let observedGcpFlavor = '';
  const gcp = gcpMetadata({
    fetch: (async (input, init) => {
      observedGcpUrl = String(input);
      observedGcpFlavor = (init?.headers as Record<string, string>)?.['Metadata-Flavor'] ?? '';
      return new Response('eyJ.gcp-id.sig\n', { status: 200 });
    }) as typeof fetch,
  });
  assert.equal(await gcp.getAssertion({ audience: 'https://engine.example' }), 'eyJ.gcp-id.sig');
  assert.equal(
    observedGcpUrl,
    'http://169.254.169.254/computeMetadata/v1/instance/service-accounts/default/identity?audience=https%3A%2F%2Fengine.example&format=full',
  );
  assert.equal(observedGcpFlavor, 'Google');

  // 5. custom propagates AbortSignal cancellation and detaches inFlight atomically so the next caller succeeds immediately.
  let sawAbort = false;
  let attemptNum = 0;
  const abortController = new AbortController();
  const slowThenFastAdapter = custom(({ signal }) => {
    attemptNum += 1;
    // Hold the first call open until aborted, then fail slowly after abort to catch stale inFlight reuse.
    if (attemptNum === 1) {
      return new Promise<string>((_resolve, reject) => {
        signal?.addEventListener('abort', () => {
          sawAbort = true;
          setTimeout(() => reject(new Error('dying-refresh')), 30);
        });
      });
    }
    return 'eyJ.fresh-after-cancel.sig';
  });
  const mock = await startMockServer(t, (_req, res, recorded) => {
    // Serve exchange and execute so the immediately following caller proves a fresh refresh ran.
    if (recorded.url === '/v1/tokens/exchange') {
      sendJson(res, 200, makeExchangeResponse('eyJ.post-cancel-tok.sig', 300));
      return;
    }
    sendJson(res, 200, { executionId: 'exec_after_cancel', status: 'succeeded', output: { recovered: true } });
  });
  const cancelClient = createFused({
    engineUrl: mock.origin,
    auth: oidc({ grant: 'checkout-backend', assertion: slowThenFastAdapter }),
  });
  const callPromise = cancelClient.call('acme:ping', {}, { signal: abortController.signal });
  setTimeout(() => abortController.abort(), 15);
  await assert.rejects(
    callPromise,
    err => err instanceof FusedRuntimeError && err.code === 'RUNTIME_CANCELLED',
  );
  assert.equal(sawAbort, true);
  // Immediately invoke a new call while the aborted first attempt is still tearing down — must start fresh and succeed.
  const recoveredRes = await cancelClient.call('acme:ping', {});
  assert.equal(recoveredRes.status, 'succeeded');
  assert.deepEqual(recoveredRes.output, { recovered: true });
  assert.equal(attemptNum, 2);
});

// cliDevAuth executes fused-cli without shell and directly mints without a second /v1/tokens/exchange hop.
test('cliDevAuth invokes fused-cli directly without shell or double-exchange and supports per-stream auth', async t => {
  const binDir = mkdtempSync(join(tmpdir(), 'fused-cli-stub-'));
  t.after(() => rmSync(binDir, { recursive: true, force: true }));

  const argsLog = join(binDir, 'argv.json');
  const stubPath = join(binDir, 'fused-cli');
  writeFileSync(
    stubPath,
    `#!/usr/bin/env node
const fs = require('node:fs');
fs.writeFileSync(${JSON.stringify(argsLog)}, JSON.stringify(process.argv.slice(2)));
process.stdout.write(JSON.stringify({ access_token: 'eyJ.cli-dev-jwt.sig', expires_in: 300, token_type: 'Bearer' }));
`,
    'utf8',
  );
  chmodSync(stubPath, 0o755);
  patchEnv(t, { PATH: `${binDir}:${process.env.PATH ?? ''}` });

  let exchangeHits = 0;
  const mock = await startMockServer(t, (_req, res, recorded) => {
    if (recorded.url === '/v1/tokens/exchange') {
      exchangeHits += 1;
      sendJson(res, 500, { error: { code: 'should_not_exchange' } });
      return;
    }
    if (recorded.url === '/v1/execute') {
      assert.equal(recorded.headers.authorization, 'Bearer eyJ.cli-dev-jwt.sig');
      sendJson(res, 200, { executionId: 'exec_cli_1', status: 'succeeded', output: { dev: true } });
      return;
    }
    if (recorded.url.startsWith('/v1/events/stream')) {
      assert.equal(recorded.headers.authorization, 'Bearer eyJ.cli-dev-jwt.sig');
      res.writeHead(200, { 'Content-Type': 'text/event-stream' });
      res.write('event: ping\ndata: {"ok":true}\n\n');
      res.end();
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  // Direct usage: `auth: cliDevAuth({ grant, binaryPath })` on loopback origin.
  const directClient = createFused({
    engineUrl: mock.origin,
    auth: cliDevAuth({ grant: 'checkout-dev', binaryPath: stubPath }),
  });
  const directRes = await directClient.call('acme:ping', {});
  assert.equal(directRes.status, 'succeeded');
  assert.deepEqual(directRes.output, { dev: true });
  assert.equal(exchangeHits, 0);

  // Adapter usage inside `oidc({ grant, assertion: cliDevAuth(...) })` must also skip /v1/tokens/exchange.
  const wrappedClient = createFused({
    engineUrl: mock.origin,
    auth: oidc({ grant: 'checkout-dev', assertion: cliDevAuth() }),
  });
  const wrappedRes = await wrappedClient.call('acme:ping', {});
  assert.equal(wrappedRes.status, 'succeeded');
  assert.deepEqual(wrappedRes.output, { dev: true });
  assert.equal(exchangeHits, 0);

  // Verify strict allowlisted argv passed directly to execFile (`grant mint <grant> --json`).
  const recordedArgv = JSON.parse(await import('node:fs/promises').then(fs => fs.readFile(argsLog, 'utf8')));
  assert.deepEqual(recordedArgv, ['grant', 'mint', 'checkout-dev', '--json']);

  // Verify `streamEvents({ auth })` allows overriding dynamic auth per SSE subscription.
  const staticClient = createFused({ engineUrl: mock.origin, token: 'fused-static-unrelated' });
  const events = [];
  for await (const ev of staticClient.streamEvents({
    auth: cliDevAuth({ grant: 'checkout-dev' }),
  })) {
    events.push(ev);
  }
  assert.deepEqual(events, [{ event: 'ping', data: '{"ok":true}' }]);
  assert.equal(exchangeHits, 0);
});

/** Verify `oidc({ narrow })` and `fused.auth.mint()` validate surface-qualified MCP/A2A operations and base-keyed pins. */
test('oidc() and fused.auth.mint() admit surface-qualified MCP/A2A operations and reject unknown surfaces or surface-keyed pins', async t => {
  let lastExchangeBody: Record<string, unknown> | undefined;
  const mock = await startMockServer(t, (_req, res, recorded) => {
    // Capture exchange payloads so we can verify exact allowlists and base-keyed version_pins.
    if (recorded.url === '/v1/tokens/exchange') {
      lastExchangeBody = JSON.parse(recorded.bodyText) as Record<string, unknown>;
      sendJson(res, 200, {
        access_token: 'eyJ.surface-minted.sig',
        token_type: 'Bearer',
        expires_in: 600,
      });
      return;
    }
    sendJson(res, 404, { error: { code: 'not_found' } });
  });

  const client = createFused({
    engineUrl: mock.origin,
    auth: oidc({
      grant: 'multi-surface-grant',
      assertion: custom(() => 'eyJ.workload-assertion.sig'),
      narrow: {
        allow: ['github-mcp/mcp:*', '@local/stripe/mcp:get_stripe_account_info', 'dispute-agent/a2a:sendMessage'],
        versionPins: { 'github-mcp': '1', '@local/stripe': '1.0.0' },
      },
    }),
  });

  // One-off `mint()` with surface-qualified ops & wildcards succeeds cleanly.
  const minted = await client.auth.mint({
    allow: ['github-mcp/mcp:get_me', '@org/dispute-agent/a2a:*'],
    versionPins: { 'github-mcp': '1.0.0', '@org/dispute-agent': '1' },
    bindings: [{ service: '@org/dispute-agent', endUserRef: 'user_7' }],
  });
  assert.equal(minted.accessToken, 'eyJ.surface-minted.sig');
  assert.deepEqual(lastExchangeBody?.allow, ['github-mcp/mcp:get_me', '@org/dispute-agent/a2a:*']);
  assert.deepEqual(lastExchangeBody?.version_pins, { 'github-mcp': '1.0.0', '@org/dispute-agent': '1' });

  // Invalid surfaces or surface-qualified `versionPins` / `bindings` fail closed locally in both `oidc()` and `mint()`.
  assert.throws(
    () =>
      oidc({
        grant: 'bad-grant',
        assertion: custom(() => 'eyJ.a.b'),
        narrow: { allow: ['stripe/foo:bar'] },
      }),
    /Invalid Fused allow operation/,
  );
  assert.throws(
    () =>
      oidc({
        grant: 'bad-grant',
        assertion: custom(() => 'eyJ.a.b'),
        narrow: { versionPins: { 'stripe/mcp': '1.0.0' } },
      }),
    /Invalid Fused versionPins target/,
  );
  await assert.rejects(
    client.auth.mint({ allow: ['@local/stripe/foo:bar'] }),
    /Invalid Fused allow operation/,
  );
  await assert.rejects(
    client.auth.mint({ versionPins: { '@local/stripe/a2a': '1.0.0' } }),
    /Invalid Fused versionPins target/,
  );
  await assert.rejects(
    client.auth.mint({ bindings: [{ service: 'stripe/mcp', endUserRef: 'user_7' }] }),
    /Invalid Fused binding service/,
  );
});
