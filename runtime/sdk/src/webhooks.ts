import * as grpc from '@grpc/grpc-js';
import { EngineError, EngineService, buildMetadata, engineAddress } from './client.js';
import {
  CONTROL_OR_SPACE_PATTERN,
  DEFAULT_MAX_RESPONSE_BYTES,
  validateBoundedString,
  validateMaxResponseBytes,
  validateToken,
  validateUuid,
} from './validation.js';

const MAX_RECEIVER_NAME_LENGTH = 256;
const MAX_EVENT_NAME_LENGTH = 256;

/** Connection and durable-consumer options for subscribing to Fused webhook events over gRPC. */
export interface WebhookSubscriptionOptions {
  grpcUrl: string;
  appId: string;
  token: string;
  receiverName: string;
  events: ReadonlyArray<string>;
  maxResponseBytes?: number;
  signal?: AbortSignal;
}

/** Decoded inbound webhook event pushed by Engine's SubscribeWebhooks stream. */
export interface WebhookEventMessage {
  id: string;
  event: string;
  payload: unknown;
}

/** Handle representing one active gRPC SubscribeWebhooks bidirectional stream. */
export interface WebhookSubscription {
  readonly receiverName: string;
  readonly ready: Promise<string>;
  onEvent(handler: (event: WebhookEventMessage) => void): void;
  onError(handler: (error: EngineError) => void): void;
  ack(eventId: string): void;
  nack(eventId: string, reason?: string): void;
  close(): void;
}

/** Validate receiver identity and subscribed event types before opening a durable consumer stream. */
function validateSubscriptionOptions(options: WebhookSubscriptionOptions): void {
  // Stream auth requires an immutable Engine app UUID, matching unary execution calls.
  validateUuid(options.appId, 'An immutable Engine app UUID is required');
  // Keep authentication metadata bounded and free of header control characters.
  validateToken(options.token);
  // Receiver names key Engine's durable queue group, so blank or control-bearing names are unsafe.
  validateBoundedString(options.receiverName, MAX_RECEIVER_NAME_LENGTH, CONTROL_OR_SPACE_PATTERN, 'Invalid webhook receiver name');
  // At least one event type must be declared so Engine binds an explicit subscription filter.
  if (!Array.isArray(options.events) || options.events.length === 0) {
    throw new Error('At least one webhook event type is required');
  }
  for (const eventName of options.events) {
    // Reject malformed event filters before writing the initial subscribe frame.
    validateBoundedString(eventName, MAX_EVENT_NAME_LENGTH, CONTROL_OR_SPACE_PATTERN, 'Invalid webhook event type');
  }
  // Reject unsafe response allocation limits before configuring the gRPC channel.
  validateMaxResponseBytes(options.maxResponseBytes);
}

/** Decode a pushed protobuf WebhookEvent frame without leaking malformed raw bytes. */
function decodeWebhookEvent(raw: { id?: string; event?: string; payload?: Uint8Array }): WebhookEventMessage {
  const id = typeof raw.id === 'string' ? raw.id : '';
  const event = typeof raw.event === 'string' ? raw.event : '';
  // Empty payloads map to null; non-empty payloads are expected to be JSON encoded by Engine.
  const payload =
    raw.payload && raw.payload.length > 0
      ? JSON.parse(Buffer.from(raw.payload).toString('utf8'))
      : null;
  return { id, event, payload };
}

/**
 * Isolated gRPC webhook subscriber for apps that opt into durable inbound events.
 * Kept in the ./webhooks subpath so HTTP-only apps never import @grpc/grpc-js.
 */
export class WebhookTransport {
  private readonly client: grpc.Client;
  private readonly options: WebhookSubscriptionOptions;
  private closed = false;

  /** Validate options and open a dedicated TLS-enforced gRPC channel for webhook streams. */
  constructor(options: WebhookSubscriptionOptions) {
    validateSubscriptionOptions(options);
    const address = engineAddress(options.grpcUrl);
    this.options = { ...options, events: [...options.events] };
    // Disable automatic gRPC retries because stream lifecycle is owned by the durable consumer.
    this.client = new EngineService(
      address.target,
      address.secure ? grpc.credentials.createSsl() : grpc.credentials.createInsecure(),
      {
        'grpc.enable_retries': 0,
        'grpc.max_receive_message_length': options.maxResponseBytes ?? DEFAULT_MAX_RESPONSE_BYTES,
      },
    );
  }

  /** Open the bidirectional SubscribeWebhooks stream and send the single initial subscribe message. */
  subscribe(): WebhookSubscription {
    // Disallow opening new streams once the transport has been closed.
    if (this.closed) {
      throw new EngineError('ENGINE_CLOSED');
    }
    this.options.signal?.throwIfAborted();
    const stream = (this.client as any).SubscribeWebhooks(
      buildMetadata(this.options.appId, this.options.token),
    ) as grpc.ClientDuplexStream<any, any>;

    let closed = false;
    let readySettled = false;
    const eventHandlers: Array<(event: WebhookEventMessage) => void> = [];
    const errorHandlers: Array<(error: EngineError) => void> = [];

    let resolveReady!: (receiverName: string) => void;
    let rejectReady!: (error: EngineError) => void;
    const ready = new Promise<string>((resolve, reject) => {
      resolveReady = resolve;
      rejectReady = reject;
    });

    /** Deliver sanitized stream errors to ready promise (if pending) and registered handlers. */
    const emitError = (error: EngineError): void => {
      // Settle readiness failure once before notifying active subscribers.
      if (!readySettled) {
        readySettled = true;
        rejectReady(error);
      }
      for (const handler of errorHandlers) {
        handler(error);
      }
    };

    /** Close the duplex stream once and remove any abort listener. */
    const close = (): void => {
      // Repeated close calls are harmless to support idempotent shutdown paths.
      if (closed) return;
      closed = true;
      this.options.signal?.removeEventListener('abort', onAbort);
      stream.end();
      stream.cancel();
    };

    /** Cancel the active webhook stream when the caller's AbortSignal fires. */
    const onAbort = (): void => {
      // Close the stream before notifying error handlers so a throwing callback cannot leak the open stream.
      close();
      emitError(new EngineError('ENGINE_CANCELLED'));
    };
    this.options.signal?.addEventListener('abort', onAbort, { once: true });

    stream.on('data', (message: { subscribed?: { receiver_name?: string }; event?: { id?: string; event?: string; payload?: Uint8Array } }) => {
      // Ignore frames received after shutdown to prevent late callbacks.
      if (closed) return;
      // The first server acknowledgment confirms Engine bound the durable consumer.
      if (message.subscribed && !readySettled) {
        readySettled = true;
        resolveReady(message.subscribed.receiver_name || this.options.receiverName);
        return;
      }
      // Decode pushed events into plain JSON payloads before invoking user callbacks.
      if (message.event) {
        let decoded: WebhookEventMessage;
        try {
          decoded = decodeWebhookEvent(message.event);
        } catch {
          // Only decode failures map to ENGINE_RESPONSE_INVALID; user callback errors must not be masked here.
          emitError(new EngineError('ENGINE_RESPONSE_INVALID'));
          return;
        }
        // Dispatch to subscriber handlers outside the decode catch so caller exceptions propagate directly.
        for (const handler of eventHandlers) {
          handler(decoded);
        }
      }
    });

    stream.on('error', (error: grpc.ServiceError) => {
      // Suppress teardown errors produced after intentional caller closure.
      if (closed) return;
      emitError(new EngineError('ENGINE_RPC_FAILED', error.code));
      close();
    });

    stream.on('end', () => {
      // Surface unexpected remote closure if the subscription was never acknowledged.
      if (!readySettled) {
        emitError(new EngineError('ENGINE_CLOSED'));
      }
      close();
    });

    // Engine requires exactly one WebhookSubscribe message as the first client frame.
    stream.write({
      subscribe: {
        receiver_name: this.options.receiverName,
        events: [...this.options.events],
      },
    });

    return {
      receiverName: this.options.receiverName,
      ready,
      /** Register a listener invoked for each decoded webhook event frame on this stream. */
      onEvent(handler: (event: WebhookEventMessage) => void): void {
        eventHandlers.push(handler);
      },
      /** Register a listener invoked when the stream encounters a transport, decode, or cancellation error. */
      onError(handler: (error: EngineError) => void): void {
        errorHandlers.push(handler);
      },
      /** Acknowledge delivery of a processed webhook event so Engine advances the durable consumer cursor. */
      ack(eventId: string): void {
        // Reject writes on closed streams before validating per-frame arguments.
        if (closed) throw new EngineError('ENGINE_CLOSED');
        // Reject empty event IDs explicitly instead of misreporting an open stream as closed.
        if (!eventId) throw new Error('Invalid webhook event id');
        stream.write({ ack: { event_id: eventId } });
      },
      /** Negative-acknowledge a webhook event so Engine may redeliver it, optionally recording a reason. */
      nack(eventId: string, reason?: string): void {
        // Reject writes on closed streams before validating per-frame arguments.
        if (closed) throw new EngineError('ENGINE_CLOSED');
        // Reject empty event IDs explicitly instead of misreporting an open stream as closed.
        if (!eventId) throw new Error('Invalid webhook event id');
        stream.write({ nack: { event_id: eventId, ...(reason === undefined ? {} : { reason }) } });
      },
      close,
    };
  }

  /** Close the underlying gRPC channel so webhook resources are released cleanly. */
  close(): void {
    // Idempotent close prevents duplicate teardown errors in finally blocks.
    if (this.closed) return;
    this.closed = true;
    this.client.close();
  }
}

/** Convenience helper to open a durable gRPC webhook subscription using isolated @grpc/grpc-js code. */
export function subscribeWebhooks(options: WebhookSubscriptionOptions): WebhookSubscription & { dispose(): void } {
  const transport = new WebhookTransport(options);
  const subscription = transport.subscribe();
  return {
    ...subscription,
    /** Close the active stream first and then tear down its dedicated gRPC channel. */
    dispose(): void {
      subscription.close();
      transport.close();
    },
  };
}
