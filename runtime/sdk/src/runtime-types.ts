/**
 * Augmentable flat-catalog map pairing each `"service:operation"` or `"app:function"` key
 * with its `{ input, output }` contract.
 *
 * Empty by default so dynamic callers work immediately; `fused-cli sync` augments this
 * interface via `declare module "@fused/runtime"` for compile-time safety and autocomplete.
 */
export interface FusedCatalog {}

/** Structural shape of a single flat-catalog operation entry. */
export interface FusedCatalogEntry<TInput = unknown, TOutput = unknown> {
  input?: TInput;
  output: TOutput;
}

/** String operation keys defined in a catalog (evaluates to `never` when unaugmented). */
export type FusedOperationName<TCatalog = FusedCatalog> = Extract<keyof TCatalog, string>;

/** True when a catalog has no concrete operation keys and should operate in dynamic mode. */
export type IsDynamicFusedCatalog<TCatalog = FusedCatalog> =
  [FusedOperationName<TCatalog>] extends [never]
    ? true
    : string extends FusedOperationName<TCatalog>
      ? true
      : false;

/** Operation name parameter type enabled only when operating in dynamic/untyped mode. */
export type FusedDynamicOperationName<TCatalog = FusedCatalog> =
  IsDynamicFusedCatalog<TCatalog> extends true ? string : never;

/** Allowed operation string with catalog autocomplete while still permitting target wildcards (such as `"service:*"`). */
export type FusedAllowOperation<TCatalog = FusedCatalog> =
  IsDynamicFusedCatalog<TCatalog> extends true
    ? string
    : FusedOperationName<TCatalog> | (string & {});

/** Extracts the declared input type for a catalog operation. */
export type FusedOperationInput<
  TOperation extends FusedOperationName<TCatalog>,
  TCatalog = FusedCatalog,
> = 'input' extends keyof TCatalog[TOperation] ? TCatalog[TOperation]['input'] : undefined;

/** Extracts the declared output type for a catalog operation. */
export type FusedOperationOutput<
  TOperation extends FusedOperationName<TCatalog>,
  TCatalog = FusedCatalog,
> = TCatalog[TOperation] extends { output: infer TOutput } ? TOutput : unknown;

/**
 * Determines whether callers may omit the `input` argument for a catalog operation.
 * Optional `input?` properties, `undefined`-accepting inputs, and empty-object contracts
 * (such as `Record<string, never>` or all-optional structs) allow omitting `input`.
 */
export type IsOptionalFusedInput<
  TCatalog,
  TOperation extends FusedOperationName<TCatalog>,
> = 'input' extends keyof TCatalog[TOperation]
  ? {} extends Pick<TCatalog[TOperation], 'input'>
    ? true
    : undefined extends TCatalog[TOperation]['input']
      ? true
      : {} extends TCatalog[TOperation]['input']
        ? true
        : false
  : true;

/** Tuple of `(input, options?)` arguments enforced for a typed catalog operation call. */
export type FusedCallArgs<
  TCatalog,
  TOperation extends FusedOperationName<TCatalog>,
> = IsOptionalFusedInput<TCatalog, TOperation> extends true
  ? [input?: FusedOperationInput<TOperation, TCatalog>, options?: CallOptions]
  : [input: FusedOperationInput<TOperation, TCatalog>, options?: CallOptions];

/** Runtime transport planes that an Execution Token may authorize. */
export type RuntimeTransport = 'runtime' | 'mcp' | 'webhooks';

/** Non-secret connection routing selectors evaluated inside the Execution Token's bound scope. */
export interface RuntimeSelector {
  endUserRef?: string;
  authType?: string;
  authName?: string;
  resourceId?: string;
  environment?: string;
  /** Optional browser return URL when Engine generates an in-band OAuth connect link. */
  returnUrl?: string;
}

/** Provider-neutral pagination ceiling forwarded to Engine's policy-bounded paginator. */
export interface RuntimePaginationOptions {
  maxPages: number;
}

/** Shared per-request cancellation and deadline overrides. */
export interface RuntimeRequestOptions {
  /** Caller-controlled cancellation signal combined with the request timeout. */
  signal?: AbortSignal;
  /** Optional per-request timeout in milliseconds overriding the client default. */
  timeoutMs?: number;
}

/** Configuration for creating a universal HTTP Fused runtime client. */
export interface FusedRuntimeOptions {
  /** Engine HTTP(S) origin. TLS is mandatory except for explicit loopback IPs (`127.x.x.x`, `::1`). */
  engineUrl: string;
  /** Static workspace Execution Token presented as a Bearer credential (mutually exclusive with `auth`). */
  token?: string;
  /** Dynamic authentication provider such as `oidc(...)` or `cliDevAuth(...)` (mutually exclusive with `token`). */
  auth?: FusedAuthProvider;
  /** Default per-request timeout in milliseconds (1..600000, defaults to 30000). */
  timeoutMs?: number;
  /** Maximum response body size in bytes (1..67108864, defaults to 4 MiB). */
  maxResponseBytes?: number;
  /** Optional Fetch API implementation (defaults to global `fetch`). */
  fetch?: typeof fetch;
}

/** Per-invocation controls for `fused.call`. */
export interface CallOptions extends RuntimeRequestOptions {
  /** Explicit caller idempotency key; auto-generated via `crypto.randomUUID()` when omitted unless `idempotency` is `false`. */
  idempotencyKey?: string;
  /** Set to `false` to omit the `Idempotency-Key` header for this call. */
  idempotency?: boolean;
  /** Optional non-secret end-user / auth connection selector. */
  selector?: RuntimeSelector;
  /** Optional page-count ceiling for paginated operations. */
  pagination?: RuntimePaginationOptions;
  /** Optional bounded wait preference in seconds (0..30), sent via `Prefer: wait=<n>`. */
  waitSeconds?: number;
  /** Request asynchronous execution (`Prefer: respond-async`), returning a pending receipt when not yet terminal. */
  async?: boolean;
}

/** Per-request options for reading an execution receipt by ID. */
export interface ExecutionGetOptions extends RuntimeRequestOptions {
  /** Optional caller-held execution read handle sent via `X-Execution-Read-Handle`. */
  readHandle?: string;
}

/** Per-request options for re-running an existing durable execution. */
export interface ExecutionRerunOptions extends RuntimeRequestOptions {
  /** Optional caller-held execution read handle sent via `X-Execution-Read-Handle`. */
  readHandle?: string;
  /** Explicit idempotency key for the rerun request. */
  idempotencyKey?: string;
  /** Set to `false` to omit the `Idempotency-Key` header for this rerun. */
  idempotency?: boolean;
  /** Optional bounded wait preference in seconds (0..30), sent via `Prefer: wait=<n>`. */
  waitSeconds?: number;
  /** Request asynchronous rerun execution (`Prefer: respond-async`). */
  async?: boolean;
}

/** Lifecycle status reported by Engine on an execution receipt. */
export type ExecutionStatus =
  | 'queued'
  | 'pending'
  | 'running'
  | 'succeeded'
  | 'completed'
  | 'failed'
  | 'cancelled'
  | 'indeterminate'
  | 'action_required';

/** Bounded, sanitized error detail attached to a failed or action_required execution receipt. */
export interface ExecutionErrorDetail {
  readonly code: string;
  readonly message?: string;
  readonly retryable?: boolean;
}

/** Actionable end-user remediation metadata (such as an in-band OAuth connect link) attached to `action_required` receipts. */
export interface ExecutionActionRequired {
  readonly type: 'oauth_connect' | (string & {});
  readonly reason: 'connection_required' | 'reconnect_required' | (string & {});
  readonly service: string;
  readonly authName?: string;
  readonly authorizeUrl: string;
  readonly expiresAt: string;
}

/** Shared durable metadata fields present across every `ExecutionReceipt` status variant. */
export interface ExecutionReceiptBase {
  readonly executionId: string;
  readonly operation?: string;
  readonly kind?: 'service' | 'app' | (string & {});
  readonly statusCode?: number;
  readonly readHandle?: string;
  readonly bucketId?: string;
  readonly tokenId?: string;
  readonly parentTokenId?: string | null;
  readonly authConnectionId?: string;
  readonly idempotencyKey?: string;
  readonly replayed?: boolean;
  readonly attempt?: number;
  readonly createdAt?: string;
  readonly completedAt?: string;
}

/** Terminal successful execution receipt carrying the validated operation `output`. */
export interface CompletedExecutionReceipt<T = unknown> extends ExecutionReceiptBase {
  readonly status: 'completed' | 'succeeded';
  readonly output: T;
  readonly actionRequired?: undefined;
  readonly error?: undefined;
}

/** Actionable execution receipt requesting end-user remediation (such as completing OAuth) before retrying or rerunning. */
export interface ActionRequiredExecutionReceipt extends ExecutionReceiptBase {
  readonly status: 'action_required';
  readonly output?: undefined;
  readonly actionRequired: ExecutionActionRequired;
  readonly error?: ExecutionErrorDetail;
}

/** Non-terminal execution receipt returned for asynchronous or in-progress executions. */
export interface PendingExecutionReceipt extends ExecutionReceiptBase {
  readonly status: 'queued' | 'pending' | 'running';
  readonly output?: undefined;
  readonly actionRequired?: undefined;
  readonly error?: undefined;
}

/** Terminal unsuccessful execution receipt carrying a bounded, sanitized `error` reason. */
export interface FailedExecutionReceipt extends ExecutionReceiptBase {
  readonly status: 'failed' | 'cancelled' | 'indeterminate';
  readonly output?: undefined;
  readonly actionRequired?: undefined;
  readonly error: ExecutionErrorDetail;
}

/**
 * Discriminated execution receipt envelope returned by `fused.call`, `executions.get`, and `executions.rerun`.
 *
 * Narrow on `receipt.status` to access typed `output` (`'completed' | 'succeeded'`),
 * `actionRequired` (`'action_required'`), or `error` (`'failed' | 'cancelled' | 'indeterminate'`).
 */
export type ExecutionReceipt<T = unknown> =
  | CompletedExecutionReceipt<T>
  | ActionRequiredExecutionReceipt
  | PendingExecutionReceipt
  | FailedExecutionReceipt;

/** Generic JSON Schema object returned by `GET /v1/catalog`. */
export type JsonSchema = Record<string, unknown>;

/** Operation idempotency enforcement mode declared by Engine. */
export type IdempotencyMode = 'on' | 'off' | 'required' | (string & {});

/** Flat-catalog operation metadata visible to the presenting Execution Token. */
export interface CatalogOperationDescriptor {
  readonly operation: string;
  readonly kind: 'service' | 'app' | (string & {});
  readonly target?: string;
  readonly version?: string;
  readonly description?: string;
  readonly idempotency?: IdempotencyMode;
  readonly inputSchema?: JsonSchema;
  readonly outputSchema?: JsonSchema;
  readonly inputOptional?: boolean;
}

/** Inbound webhook event metadata visible to the presenting Execution Token. */
export interface CatalogEventDescriptor {
  readonly event: string;
  readonly service?: string;
  readonly webhookName?: string;
  readonly description?: string;
  readonly payloadSchema?: JsonSchema;
}

/** Token-filtered catalog discovery response returned by `GET /v1/catalog`. */
export interface CatalogResponse {
  readonly schemaVersion?: string;
  readonly operations: readonly CatalogOperationDescriptor[];
  readonly events: readonly CatalogEventDescriptor[];
  readonly transports?: readonly RuntimeTransport[];
}

/** Fixed end-user OAuth/OIDC connection binding requested when minting a substitute token. */
export interface SubstituteTokenBinding {
  readonly service: string;
  readonly authName?: string;
  readonly endUserRef?: string;
  readonly resourceId?: string;
}

/** Request payload for deriving a depth-1 narrowed substitute token from a delegable parent token. */
export interface CreateSubstituteTokenRequest<TCatalog = FusedCatalog> {
  readonly name: string;
  readonly allow?: readonly FusedAllowOperation<TCatalog>[];
  /** Optional per-target version pins (for example `{ "acme-billing": "1.0.0" }`), serialized to `version_pins`. */
  readonly versionPins?: Readonly<Record<string, string>>;
  readonly events?: readonly string[];
  readonly transports?: readonly RuntimeTransport[];
  readonly bindings?: readonly SubstituteTokenBinding[];
  /** Requested substitute token lifetime in seconds (mutually exclusive with `expiresAt`). */
  readonly expiresIn?: number;
  /** Absolute RFC 3339 expiry timestamp (mutually exclusive with `expiresIn`). */
  readonly expiresAt?: string;
  /** Optional per-minute rate ceiling (must not exceed the parent token's ceiling). */
  readonly rateLimitRpm?: number;
  /** Optional concurrency ceiling (must not exceed the parent token's ceiling). */
  readonly concurrencyLimit?: number;
}

/** One-time response returned by `POST /v1/tokens/substitute`. */
export interface CreateSubstituteTokenResponse {
  /** One-time plaintext substitute token secret (`fused-sub-...`). */
  readonly token: string;
  /** Durable substitute token UUID. */
  readonly tokenId: string;
  /** Parent root Execution Token UUID recorded for lineage and cascading revocation. */
  readonly parentTokenId: string;
  readonly name?: string;
  readonly allow?: readonly string[];
  readonly versionPins?: Readonly<Record<string, string>>;
  readonly events?: readonly string[];
  readonly transports?: readonly RuntimeTransport[];
  readonly expiresAt?: string;
  readonly rateLimitRpm?: number;
  readonly concurrencyLimit?: number;
  /** Depth-1 invariant: substitute tokens are never permitted to delegate further. */
  readonly canDelegate: false;
}

/** Fixed connection binding requested when narrowing an exchanged Execution Token. */
export type ExchangeTokenBinding = SubstituteTokenBinding;

/** Context supplied to a workload OIDC assertion adapter when acquiring a fresh JWT. */
export interface OidcAssertionContext {
  /** Target OIDC audience (defaults to the normalized Fused Engine origin). */
  readonly audience: string;
  /** Optional cancellation signal bound to the exchange attempt. */
  readonly signal?: AbortSignal;
}

/** Workload identity assertion provider producing a signed OIDC JWT for token exchange. */
export interface OidcAssertionProvider {
  /** Acquire a fresh workload OIDC JWT for the requested audience. */
  getAssertion(context: OidcAssertionContext): string | Promise<string>;
}

/** Static string or sync/async callback supplying an optional end-user OIDC actor JWT. */
export type ActorTokenSource =
  | string
  | ((context: { readonly signal?: AbortSignal }) => string | Promise<string>);

/** Optional monotonic narrowing controls applied during `POST /v1/tokens/exchange`. */
export interface OidcNarrowOptions<TCatalog = FusedCatalog> {
  readonly name?: string;
  readonly allow?: readonly FusedAllowOperation<TCatalog>[];
  readonly versionPins?: Readonly<Record<string, string>>;
  readonly events?: readonly string[];
  readonly transports?: readonly RuntimeTransport[];
  readonly bindings?: readonly ExchangeTokenBinding[];
  readonly expiresIn?: number;
  readonly rateLimitRpm?: number;
  readonly concurrencyLimit?: number;
}

/** Options for configuring OIDC auto-minting authentication against a Fused Execution Grant. */
export interface OidcOptions<TCatalog = FusedCatalog> {
  /** Target Execution Grant name or UUID. */
  readonly grant: string;
  /** Optional workload assertion adapter (defaults to auto-detection chain). */
  readonly assertion?: OidcAssertionProvider;
  /** Optional end-user OIDC actor JWT string or sync/async callback. */
  readonly actorToken?: ActorTokenSource;
  /** Optional monotonic scope, transport, binding, TTL, and quota narrowing. */
  readonly narrow?: OidcNarrowOptions<TCatalog>;
  /** Optional OIDC audience override (defaults to the normalized `engineUrl` origin). */
  readonly audience?: string;
}

/** Options for the Kubernetes projected ServiceAccount token file adapter. */
export interface K8sServiceAccountOptions {
  /** Explicit projected ServiceAccount JWT path (defaults to `/var/run/secrets/tokens/fused-oidc` with standard K8s fallback). */
  readonly path?: string;
}

/** Options for the GitHub Actions OIDC assertion adapter. */
export interface GitHubActionsOptions {
  /** Optional OIDC audience override (defaults to the normalized `engineUrl` origin). */
  readonly audience?: string;
  /** Optional override for `ACTIONS_ID_TOKEN_REQUEST_URL` (must use `https://`). */
  readonly requestUrl?: string;
  /** Optional override for `ACTIONS_ID_TOKEN_REQUEST_TOKEN`. */
  readonly requestToken?: string;
  /** Optional Fetch implementation for requesting the GitHub Actions OIDC JWT. */
  readonly fetch?: typeof fetch;
}

/** Options for the GCP Cloud Run / GKE / GCE metadata identity token adapter. */
export interface GcpMetadataOptions {
  /** Optional OIDC audience override (defaults to the normalized `engineUrl` origin). */
  readonly audience?: string;
  /** Optional Fetch implementation for requesting the GCP metadata identity token. */
  readonly fetch?: typeof fetch;
}

/** Options for the AWS EKS Pod Identity / IRSA web identity token file adapter. */
export interface AwsWebIdentityOptions {
  /** Explicit token file path (defaults to `AWS_WEB_IDENTITY_TOKEN_FILE`). */
  readonly tokenFile?: string;
}

/** Options for the local-development-only `fused-cli grant mint` provider/adapter. */
export interface CliDevAuthOptions {
  /** Execution Grant name or UUID when used directly as `auth: cliDevAuth({ grant })`. */
  readonly grant?: string;
  /** Optional explicit path to the `fused-cli` binary (defaults to `"fused-cli"`). */
  readonly binaryPath?: string;
}

/** Dynamic authentication provider passed to `createFused({ auth })` or `streamEvents({ auth })`. */
export interface FusedAuthProvider {
  /** Non-secret diagnostic provider kind (`"oidc"` or `"cli_dev_auth"`). */
  readonly kind: string;
}

/** Request payload for minting a one-off narrowed token via `fused.auth.mint(...)`. */
export interface MintTokenRequest<TCatalog = FusedCatalog> extends OidcNarrowOptions<TCatalog> {
  /** Optional Grant override (defaults to the client's configured OIDC Grant). */
  readonly grant?: string;
  /** Optional end-user OIDC actor JWT string or callback for this one-off mint. */
  readonly actorToken?: ActorTokenSource;
}

/** Response envelope returned by `POST /v1/tokens/exchange` and `fused.auth.mint(...)`. */
export interface MintedToken {
  readonly accessToken: string;
  readonly issuedTokenType?: string;
  readonly tokenType: string;
  readonly expiresIn: number;
  readonly expiresAt?: string;
  readonly scope?: string;
  readonly tokenId?: string;
  readonly grantId?: string;
  readonly grantRev?: number;
  readonly principalId?: string;
  readonly canDelegate?: boolean;
}

/** Single Server-Sent Event frame emitted by `GET /v1/events/stream`. */
export interface StreamEvent {
  readonly id?: string;
  readonly event?: string;
  readonly data: string;
}

/** Initial delivery position policy for `GET /v1/events/stream` subscriptions. */
export type StreamDeliverPolicy = 'new' | 'all';

/** Options for subscribing to verified provider webhook events over `GET /v1/events/stream`. */
export interface StreamEventsOptions extends RuntimeRequestOptions {
  /** Optional subset of flat event filters forwarded via `?events=...`. */
  readonly events?: readonly string[];
  /** Optional SSE resumption cursor forwarded via `Last-Event-ID`. */
  readonly lastEventId?: string;
  /** Optional named durable JetStream consumer forwarded via `?consumer=...` (mutually exclusive with `lastEventId`). */
  readonly consumer?: string;
  /** Optional redelivery timeout in milliseconds (`5000..300000`) for a durable consumer, forwarded via `?ack_wait_ms=...`. */
  readonly ackWaitMs?: number;
  /** Optional initial delivery policy (`'new'` or `'all'`) forwarded via `?deliver=...` (mutually exclusive with `lastEventId`). */
  readonly deliver?: StreamDeliverPolicy;
  /** Optional dynamic auth provider override for this SSE stream connection. */
  readonly auth?: FusedAuthProvider;
}

/** Per-request options for negatively acknowledging a durable webhook event delivery via `POST /v1/events/nack`. */
export interface NackEventOptions extends RuntimeRequestOptions {
  /** Optional redelivery delay in milliseconds (`0..300000`). Omit or pass `0` for immediate redelivery. */
  readonly delayMs?: number;
}

/** OIDC one-off token minting operations attached to `fused.auth`. */
export interface FusedAuthClient<TCatalog = FusedCatalog> {
  /** Mint a one-off narrowed token using the client's OIDC assertion without mutating the client's cached token. */
  mint(request?: MintTokenRequest<TCatalog>, options?: RuntimeRequestOptions): Promise<MintedToken>;
}

/** Execution inspection and replay operations scoped to the presenting Execution Token. */
export interface FusedExecutionsClient {
  get<T = unknown>(executionId: string, options?: ExecutionGetOptions): Promise<ExecutionReceipt<T>>;
  rerun<T = unknown>(executionId: string, options?: ExecutionRerunOptions): Promise<ExecutionReceipt<T>>;
}

/** Request payload for starting an end-user OAuth connect session via `POST /v1/connect/sessions`. */
export interface ConnectStartRequest {
  readonly service: string;
  readonly endUserRef: string;
  readonly authType?: string;
  readonly authName?: string;
  readonly returnUrl?: string;
  readonly scopes?: readonly string[];
  readonly resourceInput?: Readonly<Record<string, string>>;
}

/** Response returned by `POST /v1/connect/sessions` with the one-time browser authorization URL. */
export interface ConnectStartResponse {
  readonly service: string;
  readonly authName?: string;
  readonly authorizeUrl: string;
  readonly expiresAt: string;
}

/** Request parameters for checking end-user OAuth readiness via `GET /v1/connect/status`. */
export interface ConnectStatusRequest {
  readonly service: string;
  readonly endUserRef: string;
  readonly authName?: string;
}

/** Response returned by `GET /v1/connect/status`. */
export interface ConnectStatusResponse {
  readonly service: string;
  readonly endUserRef: string;
  readonly connected: boolean;
  readonly status: 'connected' | 'not_connected' | 'reconnect_required' | (string & {});
  readonly authName?: string;
}

/** Runtime end-user OAuth connect helpers attached to `fused.connect`. */
export interface FusedConnectClient {
  /** Start an end-user OAuth connect session scoped strictly to the presenting Execution Token's bound bucket. */
  start(request: ConnectStartRequest, options?: RuntimeRequestOptions): Promise<ConnectStartResponse>;
  /** Check whether an end-user reference currently has an active OAuth connection for a service. */
  status(request: ConnectStatusRequest, options?: RuntimeRequestOptions): Promise<ConnectStatusResponse>;
}

/** Token delegation operations available only to explicitly delegable root Execution Tokens. */
export interface FusedTokensClient<TCatalog = FusedCatalog> {
  createSubstitute(
    request: CreateSubstituteTokenRequest<TCatalog>,
    options?: RuntimeRequestOptions,
  ): Promise<CreateSubstituteTokenResponse>;
}

/** Universal zero-dependency HTTP client for Fused Engine's single runtime surface. */
export interface FusedClient<TCatalog = FusedCatalog> {
  /** Execute a flat-catalog operation and return its discriminated `ExecutionReceipt` status envelope. */
  call<TOperation extends FusedOperationName<TCatalog>>(
    operation: TOperation,
    ...args: FusedCallArgs<TCatalog, TOperation>
  ): Promise<ExecutionReceipt<FusedOperationOutput<TOperation, TCatalog>>>;
  call<TOutput = unknown, TInput = unknown>(
    operation: FusedDynamicOperationName<TCatalog>,
    input?: TInput,
    options?: CallOptions,
  ): Promise<ExecutionReceipt<TOutput>>;

  /** Fetch the flat-catalog operations and webhook events visible to the presenting Execution Token. */
  catalog(options?: RuntimeRequestOptions): Promise<CatalogResponse>;

  /** Subscribe to verified inbound provider webhook events via `GET /v1/events/stream`. */
  streamEvents(options?: StreamEventsOptions): AsyncIterable<StreamEvent>;

  /** Acknowledge a durable webhook event delivery via `POST /v1/events/ack`. */
  ackEvent(ackToken: string, options?: RuntimeRequestOptions): Promise<void>;

  /** Negatively acknowledge a durable webhook event delivery via `POST /v1/events/nack` for immediate or delayed redelivery. */
  nackEvent(ackToken: string, options?: NackEventOptions): Promise<void>;

  /** Durable execution inspection and rerun helpers. */
  readonly executions: FusedExecutionsClient;

  /** Parent-only depth-1 substitute token derivation helpers. */
  readonly tokens: FusedTokensClient<TCatalog>;

  /** One-off OIDC token minting helpers. */
  readonly auth: FusedAuthClient<TCatalog>;

  /** End-user OAuth connect session and connection-status helpers. */
  readonly connect: FusedConnectClient;
}
