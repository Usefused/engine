import test from 'node:test';
import assert from 'node:assert/strict';
import * as grpc from '@grpc/grpc-js';
import { EventEmitter } from 'node:events';
import { EngineError, EngineService } from '../src/client.js';
import { subscribeWebhooks, WebhookTransport } from '../src/webhooks.js';

const APP_ID = '11111111-2222-4333-8444-555555555555';

/** Start an isolated loopback gRPC server implementing SubscribeWebhooks for webhook transport tests. */
async function webhookFixture(
  t: test.TestContext,
  handler: grpc.handleBidiStreamingCall<any, any>,
): Promise<{ grpcUrl: string }> {
  const server = new grpc.Server();
  server.addService(EngineService.service, { SubscribeWebhooks: handler });
  // Bind to an ephemeral loopback port so concurrent tests cannot collide.
  const port = await new Promise<number>((resolve, reject) =>
    server.bindAsync(
      '127.0.0.1:0',
      grpc.ServerCredentials.createInsecure(),
      (error, boundPort) => (error ? reject(error) : resolve(boundPort)),
    ),
  );
  // Tear down the fixture server even when test assertions fail.
  t.after(() => server.forceShutdown());
  return { grpcUrl: `http://127.0.0.1:${port}` };
}

/** Build a lightweight duplex stream stub for testing synchronous callback exception propagation. */
function createStubStream(): EventEmitter & {
  ended: boolean;
  cancelled: boolean;
  writes: unknown[];
  write(frame: unknown): void;
  end(): void;
  cancel(): void;
} {
  const emitter = new EventEmitter();
  return Object.assign(emitter, {
    ended: false,
    cancelled: false,
    writes: [] as unknown[],
    /** Record outbound frames sent by the subscription handle. */
    write(frame: unknown): void {
      this.writes.push(frame);
    },
    /** Record graceful stream termination without touching a real socket. */
    end(): void {
      this.ended = true;
    },
    /** Record stream cancellation without touching a real socket. */
    cancel(): void {
      this.cancelled = true;
    },
  });
}

// Empty event IDs must fail with a validation error on open streams, while closed streams report ENGINE_CLOSED.
test('ack and nack reject empty eventId separately from closed streams', async t => {
  const frames: unknown[] = [];
  let resolveAckFrames!: () => void;
  const ackFramesReceived = new Promise<void>(resolve => {
    resolveAckFrames = resolve;
  });
  const { grpcUrl } = await webhookFixture(t, call => {
    call.on('data', frame => {
      frames.push(frame);
      // Acknowledge the initial subscribe frame once Engine receives it.
      if (frame.subscribe) {
        call.write({ subscribed: { receiver_name: 'billing-worker' } });
      }
      // Wait for both ack and nack to arrive before closing so cancel() cannot drop them in flight.
      if (
        frames.some((entry: any) => entry.ack?.event_id === 'evt-1') &&
        frames.some((entry: any) => entry.nack?.event_id === 'evt-2' && entry.nack?.reason === 'temporary')
      ) {
        resolveAckFrames();
      }
    });
    call.on('end', () => call.end());
  });

  const subscription = subscribeWebhooks({
    grpcUrl,
    appId: APP_ID,
    token: 'test-webhook-token',
    receiverName: 'billing-worker',
    events: ['invoice.paid'],
  });
  t.after(() => subscription.dispose());

  assert.equal(await subscription.ready, 'billing-worker');

  // Empty event IDs on an open stream must never masquerade as ENGINE_CLOSED.
  assert.throws(
    () => subscription.ack(''),
    error => !(error instanceof EngineError) && /event id/i.test(String(error)),
  );
  assert.throws(
    () => subscription.nack('', 'bad'),
    error => !(error instanceof EngineError) && /event id/i.test(String(error)),
  );

  // Valid ack/nack frames remain writable while the stream is open.
  subscription.ack('evt-1');
  subscription.nack('evt-2', 'temporary');
  await ackFramesReceived;

  subscription.close();

  // After closing, both ack and nack must fail loudly with ENGINE_CLOSED.
  assert.throws(
    () => subscription.ack('evt-3'),
    error => error instanceof EngineError && error.code === 'ENGINE_CLOSED',
  );
  assert.throws(
    () => subscription.nack('evt-3'),
    error => error instanceof EngineError && error.code === 'ENGINE_CLOSED',
  );
});

// Malformed event payloads must still emit ENGINE_RESPONSE_INVALID without throwing into callers.
test('malformed webhook JSON payload emits ENGINE_RESPONSE_INVALID', async t => {
  const { grpcUrl } = await webhookFixture(t, call => {
    call.on('data', frame => {
      // Push a corrupt JSON payload immediately after acknowledging the subscription.
      if (frame.subscribe) {
        call.write({ subscribed: { receiver_name: 'billing-worker' } });
        call.write({ event: { id: 'evt-bad', event: 'invoice.paid', payload: Buffer.from('{not-json') } });
      }
    });
    call.on('end', () => call.end());
  });

  const subscription = subscribeWebhooks({
    grpcUrl,
    appId: APP_ID,
    token: 'test-webhook-token',
    receiverName: 'billing-worker',
    events: ['invoice.paid'],
  });
  t.after(() => subscription.dispose());

  let eventCalled = false;
  subscription.onEvent(() => {
    eventCalled = true;
  });

  const error = await new Promise<EngineError>(resolve => {
    subscription.onError(resolve);
  });
  assert.equal(await subscription.ready, 'billing-worker');
  assert.equal(error.code, 'ENGINE_RESPONSE_INVALID');
  assert.equal(eventCalled, false);
});

// User exceptions inside onEvent must propagate instead of being swallowed as ENGINE_RESPONSE_INVALID.
test('onEvent handler exception propagates outside decode catch block', async () => {
  const transport = new WebhookTransport({
    grpcUrl: 'http://127.0.0.1:50051',
    appId: APP_ID,
    token: 'test-webhook-token',
    receiverName: 'billing-worker',
    events: ['invoice.paid'],
  });
  const stubStream = createStubStream();
  // Swap only the private client method for deterministic synchronous EventEmitter delivery.
  (transport as any).client = {
    /** Return the in-memory duplex stream instead of opening a socket. */
    SubscribeWebhooks: () => stubStream,
    /** No-op channel teardown for the stub client. */
    close: () => {},
  };

  const subscription = transport.subscribe();
  const emittedErrors: EngineError[] = [];
  subscription.onError(error => emittedErrors.push(error));

  const handlerError = new Error('user callback failure');
  subscription.onEvent(() => {
    throw handlerError;
  });

  stubStream.emit('data', { subscribed: { receiver_name: 'billing-worker' } });
  assert.equal(await subscription.ready, 'billing-worker');

  // Expect the exact caller error to escape instead of triggering ENGINE_RESPONSE_INVALID.
  assert.throws(
    () => {
      stubStream.emit('data', {
        event: { id: 'evt-1', event: 'invoice.paid', payload: Buffer.from('{"ok":true}') },
      });
    },
    error => error === handlerError,
  );
  assert.deepEqual(emittedErrors, []);
  subscription.close();
  transport.close();
});

// Aborting a subscription must close the stream before notifying error handlers so a throwing handler cannot leak it.
test('abort closes the stream before invoking error handlers', async t => {
  const controller = new AbortController();
  const { grpcUrl } = await webhookFixture(t, call => {
    call.on('data', frame => {
      // Acknowledge readiness before the caller triggers abort.
      if (frame.subscribe) {
        call.write({ subscribed: { receiver_name: 'billing-worker' } });
      }
    });
    call.on('end', () => call.end());
  });

  const subscription = subscribeWebhooks({
    grpcUrl,
    appId: APP_ID,
    token: 'test-webhook-token',
    receiverName: 'billing-worker',
    events: ['invoice.paid'],
    signal: controller.signal,
  });
  t.after(() => subscription.dispose());

  assert.equal(await subscription.ready, 'billing-worker');

  let observedCode = '';
  let streamAlreadyClosed = false;
  subscription.onError(error => {
    observedCode = error.code;
    // Checking ack() inside onError proves close() ran before emitError().
    try {
      subscription.ack('evt-after-abort');
    } catch (ackError) {
      streamAlreadyClosed = ackError instanceof EngineError && ackError.code === 'ENGINE_CLOSED';
    }
  });

  controller.abort();
  assert.equal(observedCode, 'ENGINE_CANCELLED');
  assert.equal(streamAlreadyClosed, true);
});
