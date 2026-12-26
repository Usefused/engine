package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/requestbinding"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

const (
	// webhookSubscriptionSecretVersionPrefix versions AES-GCM ciphertexts stored in secret_ciphertext.
	webhookSubscriptionSecretVersionPrefix = "v1:"
	// webhookChannelTokenByteLength generates 256-bit URL-safe per-channel verification tokens.
	webhookChannelTokenByteLength = 32
	// defaultWebhookContractRetryDelay prevents hot-looping when a service contract cannot be loaded.
	defaultWebhookContractRetryDelay = time.Hour
	// defaultWebhookClientErrorMinDelay throttles non-auth 4xx configuration errors without giving up permanently.
	defaultWebhookClientErrorMinDelay = time.Hour
	// minWebhookRenewalScheduleLead prevents tight renewal loops if a provider issues an unexpectedly short TTL.
	minWebhookRenewalScheduleLead = time.Minute
)

// farFutureWebhookLifecycleActionAt parks non-expiring and reconnect-paused rows outside due scans.
var farFutureWebhookLifecycleActionAt = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// webhookLifecycleBackoffSchedule bounds exponential retry delays for transient lifecycle failures.
var webhookLifecycleBackoffSchedule = []time.Duration{
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	time.Hour,
	6 * time.Hour,
}

var (
	// ErrWebhookLifecycleFailed is the sanitized error returned when a retryable lifecycle step fails.
	ErrWebhookLifecycleFailed = errors.New("webhook lifecycle execution failed")
	// ErrWebhookLifecycleContractUnavailable is returned when the pinned service or lifecycle contract cannot be loaded.
	ErrWebhookLifecycleContractUnavailable = errors.New("webhook lifecycle contract unavailable")
	// errEmptyWebhookSubscriptionSecret prevents encrypting blank channel tokens or signing secrets.
	errEmptyWebhookSubscriptionSecret = errors.New("webhook subscription secret cannot be empty")
	// errWebhookLifecycleConnectionMissing distinguishes a deleted OAuth connection from transient lookup failures.
	errWebhookLifecycleConnectionMissing = errors.New("webhook lifecycle auth connection not found")
)

// WebhookLifecycleOutcome is a bounded, low-cardinality lifecycle decision safe for metrics and logs.
type WebhookLifecycleOutcome string

const (
	// WebhookLifecycleOutcomeRegistered reports a completed initial remote registration.
	WebhookLifecycleOutcomeRegistered WebhookLifecycleOutcome = "registered"
	// WebhookLifecycleOutcomeRenewed reports a completed in-place patch renewal.
	WebhookLifecycleOutcomeRenewed WebhookLifecycleOutcome = "renewed"
	// WebhookLifecycleOutcomeRotated reports a completed recreate rotation into a replacement channel.
	WebhookLifecycleOutcomeRotated WebhookLifecycleOutcome = "rotated"
	// WebhookLifecycleOutcomeStopped reports a completed channel teardown and secret wipe.
	WebhookLifecycleOutcomeStopped WebhookLifecycleOutcome = "stopped"
	// WebhookLifecycleOutcomeTransientFailure reports a retryable provider, network, or store failure.
	WebhookLifecycleOutcomeTransientFailure WebhookLifecycleOutcome = "transient_failure"
	// WebhookLifecycleOutcomeReconnectRequired reports an expired or revoked OAuth connection awaiting user consent.
	WebhookLifecycleOutcomeReconnectRequired WebhookLifecycleOutcome = "reconnect_required"
	// WebhookLifecycleOutcomeContractUnavailable reports a missing or invalid lifecycle or OpenAPI contract.
	WebhookLifecycleOutcomeContractUnavailable WebhookLifecycleOutcome = "contract_unavailable"
	// WebhookLifecycleOutcomeLeaseContended reports that another replica superseded this lease before commit.
	WebhookLifecycleOutcomeLeaseContended WebhookLifecycleOutcome = "lease_contended"
	// WebhookLifecycleOutcomeCleanupBlocked reports a teardown blocked by revoked/unauthorized credentials.
	WebhookLifecycleOutcomeCleanupBlocked WebhookLifecycleOutcome = "cleanup_blocked"
	// WebhookLifecycleOutcomeReconciliationRequired reports an ambiguous register call awaiting review before retry.
	WebhookLifecycleOutcomeReconciliationRequired WebhookLifecycleOutcome = "reconciliation_required"
	// WebhookLifecycleOutcomeNoop reports a claimed row that requires no provider action.
	WebhookLifecycleOutcomeNoop WebhookLifecycleOutcome = "noop"
)

// WebhookLifecycleResult exposes only bounded decision metadata and never secrets or raw provider payloads.
type WebhookLifecycleResult struct {
	Outcome     WebhookLifecycleOutcome
	FailureCode string
}

// WebhookLifecycleOperationExecutor executes one pinned provider operation for lifecycle hooks or hydration.
type WebhookLifecycleOperationExecutor func(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	operationID string,
	params map[string]any,
) (statusCode int, body json.RawMessage, err error)

// WebhookLifecycleHookRegisterRequest supplies Engine-owned inputs for a Manifest v2
// webhook_register hook. CallbackURL, Events, and Scope are strictly Go-enforced.
type WebhookLifecycleHookRegisterRequest struct {
	Webhook           store.WorkspaceWebhook
	Subscription      store.WebhookSubscription
	CallbackURL       string
	Events            []string
	Scope             string
	ChannelID         string
	ChannelToken      string
	SecretPaths       []string
	SealRequested     bool
	DispatchOperation WebhookLifecycleOperationExecutor
}

// WebhookLifecycleHookRegisterResult carries validated registration outputs and
// extracted provider signing secrets kept strictly in Go memory for encrypted storage.
type WebhookLifecycleHookRegisterResult struct {
	RemoteID         string
	ResourceID       string
	ExpiresAt        *time.Time
	ExtractedSecrets []string
	StatusCode       int
	Ambiguous        bool
	ErrorCode        string
}

// WebhookLifecycleHookRemoveRequest supplies immutable subscription pins for a
// Manifest v2 webhook_remove hook so later deployments cannot reinterpret an old subscription.
type WebhookLifecycleHookRemoveRequest struct {
	Webhook              store.WorkspaceWebhook
	Subscription         store.WebhookSubscription
	RegisteringAppID     uuid.UUID
	RemoveHookEntryID    string
	RemoteSubscriptionID string
	DispatchOperation    WebhookLifecycleOperationExecutor
}

// WebhookLifecycleHookRemoveResult reports bounded teardown outcomes without raw provider payloads.
type WebhookLifecycleHookRemoveResult struct {
	StatusCode           int
	Blocked              bool
	CleanupBlockedReason string
	ErrorCode            string
}

// LifecycleHookExecutor executes Manifest v2 `useWebhook` register and remove lifecycle hooks
// inside the sandbox while keeping callback URLs, remote subscription IDs, and signing secrets
// strictly enforced in Go.
type LifecycleHookExecutor interface {
	RegisterWebhookHook(ctx context.Context, req WebhookLifecycleHookRegisterRequest) (WebhookLifecycleHookRegisterResult, error)
	RemoveWebhookHook(ctx context.Context, req WebhookLifecycleHookRemoveRequest) (WebhookLifecycleHookRemoveResult, error)
}

// WebhookLifecycleCoordinatorOption configures deterministic dependencies on WebhookLifecycleCoordinator.
type WebhookLifecycleCoordinatorOption func(*WebhookLifecycleCoordinator)

// webhookLifecycleContractStore narrows service contract lookups required to execute pinned lifecycle operations.
type webhookLifecycleContractStore interface {
	GetServiceContractMetadata(context.Context, uuid.UUID, uuid.UUID) (*fusedobject.ServiceMetadata, error)
	GetServiceContractEndpointByName(context.Context, uuid.UUID, uuid.UUID, string) (*fusedobject.Endpoint, error)
}

// webhookLifecycleBindingStore narrows workspace connection binding reads used during pinned dispatch.
type webhookLifecycleBindingStore interface {
	ListWorkspaceBindingsForExecution(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, string, string) ([]store.WorkspaceConnectionBinding, error)
}

// WebhookLifecycleCoordinator executes provider-neutral webhook lifecycle hooks
// (`prepare`, `register`, `renew`, `unregister`, and `hydrate`) using pinned OpenAPI
// operations and CAS-leased subscription state transitions.
type WebhookLifecycleCoordinator struct {
	db                store.Store
	subStore          store.WebhookSubscriptionStore
	masterKey         []byte
	dispatcher        *engine.Dispatcher
	authRefresh       *AuthRefreshCoordinator
	operationExecutor WebhookLifecycleOperationExecutor
	hookExecutor      LifecycleHookExecutor
	now               func() time.Time
	randomReader      io.Reader
}

// EncryptWebhookSubscriptionSecret encrypts a per-channel token or provider signing secret
// with the 32-byte Engine master key using the versioned "v1:" AES-GCM envelope format.
func EncryptWebhookSubscriptionSecret(masterKey []byte, plaintext string) ([]byte, error) {
	// Fail closed when the Engine master key is missing or has an invalid length.
	if len(masterKey) != 32 {
		return nil, store.ErrInvalidMasterKey
	}
	// Never persist an encrypted empty string that looks like usable verification material.
	if plaintext == "" {
		return nil, errEmptyWebhookSubscriptionSecret
	}
	enc, err := store.EncryptWithDEK(masterKey, plaintext)
	if err != nil {
		return nil, fmt.Errorf("encrypt webhook subscription secret: %w", err)
	}
	return []byte(webhookSubscriptionSecretVersionPrefix + enc), nil
}

// DecryptWebhookSubscriptionSecret validates the "v1:" envelope prefix and decrypts a
// persisted webhook subscription secret with the 32-byte Engine master key.
func DecryptWebhookSubscriptionSecret(masterKey []byte, ciphertext []byte) (string, error) {
	// Fail closed when the Engine master key is missing or has an invalid length.
	if len(masterKey) != 32 {
		return "", store.ErrInvalidMasterKey
	}
	raw := string(ciphertext)
	// Reject empty or unversioned ciphertexts rather than attempting ambiguous decryption.
	if raw == "" || !strings.HasPrefix(raw, webhookSubscriptionSecretVersionPrefix) {
		return "", store.ErrInvalidCiphertext
	}
	plain, err := store.DecryptWithDEK(masterKey, strings.TrimPrefix(raw, webhookSubscriptionSecretVersionPrefix))
	if err != nil {
		return "", err
	}
	return plain, nil
}

// NewWebhookLifecycleCoordinator constructs a lifecycle coordinator backed by the Engine store
// and pinned OpenAPI dispatcher.
func NewWebhookLifecycleCoordinator(db store.Store, masterKey []byte, opts ...WebhookLifecycleCoordinatorOption) *WebhookLifecycleCoordinator {
	subStore, _ := db.(store.WebhookSubscriptionStore)
	coordinator := &WebhookLifecycleCoordinator{
		db:           db,
		subStore:     subStore,
		masterKey:    append([]byte(nil), masterKey...),
		dispatcher:   engine.NewDispatcher(),
		now:          func() time.Time { return time.Now().UTC() },
		randomReader: rand.Reader,
	}
	// Apply caller options in order so test seams override production defaults cleanly.
	for _, opt := range opts {
		if opt != nil {
			opt(coordinator)
		}
	}
	// Construct a default AuthRefreshCoordinator after options run so injected clocks align automatically.
	if coordinator.authRefresh == nil && db != nil {
		coordinator.authRefresh = NewAuthRefreshCoordinator(db, masterKey, WithAuthRefreshClock(coordinator.now))
	}
	return coordinator
}

// WithWebhookLifecycleClock overrides wall-clock time for deterministic expiry and backoff tests.
func WithWebhookLifecycleClock(now func() time.Time) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		// Ignore nil clocks so the production UTC clock remains intact.
		if now != nil {
			c.now = now
		}
	}
}

// WithWebhookLifecycleOperationExecutor injects a deterministic operation executor for unit tests.
func WithWebhookLifecycleOperationExecutor(exec WebhookLifecycleOperationExecutor) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		c.operationExecutor = exec
	}
}

// WithWebhookLifecycleHookExecutor wires the Manifest v2 useWebhook hook executor.
func WithWebhookLifecycleHookExecutor(exec LifecycleHookExecutor) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		c.hookExecutor = exec
	}
}

// SetLifecycleHookExecutor attaches a Manifest v2 useWebhook hook executor after construction
// to break startup dependency cycles cleanly without global mutable state.
func (c *WebhookLifecycleCoordinator) SetLifecycleHookExecutor(exec LifecycleHookExecutor) {
	// Ignore nil receivers safely when optional coordinator wiring is disabled in unit tests.
	if c == nil {
		return
	}
	c.hookExecutor = exec
}

// WithWebhookLifecycleAuthRefresh injects a shared AuthRefreshCoordinator so connection-scoped
// hooks reuse the Engine's OAuth token refresh and managed-auth configuration.
func WithWebhookLifecycleAuthRefresh(coordinator *AuthRefreshCoordinator) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		c.authRefresh = coordinator
	}
}

// WithWebhookLifecycleDispatcher injects a shared Engine Dispatcher for pinned provider HTTP calls.
func WithWebhookLifecycleDispatcher(dispatcher *engine.Dispatcher) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		// Ignore nil dispatchers so the default HTTP dispatcher remains usable.
		if dispatcher != nil {
			c.dispatcher = dispatcher
		}
	}
}

// WithWebhookLifecycleRandom injects a deterministic entropy reader for channel ID and token tests.
func WithWebhookLifecycleRandom(reader io.Reader) WebhookLifecycleCoordinatorOption {
	return func(c *WebhookLifecycleCoordinator) {
		// Ignore nil readers so crypto/rand remains the default entropy source.
		if reader != nil {
			c.randomReader = reader
		}
	}
}

// ExecuteHydrateOperation executes one pinned provider operation on behalf of post-ping hydration
// workers, sharing credential resolution, foreground OAuth refresh, and pinned OpenAPI dispatch.
func (c *WebhookLifecycleCoordinator) ExecuteHydrateOperation(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	operationID string,
	params map[string]any,
) (statusCode int, body json.RawMessage, err error) {
	// Guard against nil coordinator invocations from miswired worker setups.
	if c == nil {
		return 0, nil, ErrWebhookLifecycleFailed
	}
	return c.executeOperation(ctx, webhook, sub, operationID, params)
}

// ProcessClaimedSubscription advances one already-leased subscription through its next lifecycle
// transition (`pending` -> `active`, `active` -> renewed/rotated, or `draining` -> `stopped`)
// while keeping all provider HTTP I/O strictly outside database transactions.
func (c *WebhookLifecycleCoordinator) ProcessClaimedSubscription(ctx context.Context, claim store.WebhookSubscriptionClaim) (result WebhookLifecycleResult, err error) {
	ctx, span := otel.Tracer("engine").Start(ctx, "engine.webhook_lifecycle.process")
	defer func() {
		recordWebhookLifecycleSpan(span, claim.Subscription, result)
		span.End()
	}()

	// Fail closed when persistence or claim lease identity is missing.
	if c == nil || c.subStore == nil || claim.Subscription.ID == uuid.Nil || strings.TrimSpace(claim.Subscription.LeaseOwner) == "" {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "invalid_lifecycle_claim"}, ErrWebhookLifecycleFailed
	}
	now := c.now().UTC()
	lifecycle, ok := normalizeLifecycleContract(claim.Webhook.LifecyclePolicy)
	// Missing or invalid lifecycle contracts pause retries with a bounded 1h delay instead of spinning.
	if !ok {
		return c.recordContractUnavailable(ctx, claim.Subscription, "lifecycle_contract_invalid", now)
	}

	// Route each durable status to its provider-neutral state machine transition.
	switch claim.Subscription.Status {
	case store.WebhookSubscriptionStatusPending:
		return c.handleInitialRegistration(ctx, claim, lifecycle, now)
	case store.WebhookSubscriptionStatusActive:
		return c.handleRenewal(ctx, claim, lifecycle, now)
	case store.WebhookSubscriptionStatusRenewFailed:
		// A failed initial registration has no remote_id yet and retries registration; otherwise retry renewal.
		if strings.TrimSpace(claim.Subscription.RemoteID) == "" {
			return c.handleInitialRegistration(ctx, claim, lifecycle, now)
		}
		return c.handleRenewal(ctx, claim, lifecycle, now)
	case store.WebhookSubscriptionStatusDraining:
		return c.handleDraining(ctx, claim, lifecycle, now)
	default:
		// Stopped, reconnect_required, and rotating rows require no direct lifecycle action.
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeNoop}, nil
	}
}

// handleInitialRegistration executes optional prepare steps followed by register and commits
// the resulting active subscription under lease CAS.
func (c *WebhookLifecycleCoordinator) handleInitialRegistration(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (WebhookLifecycleResult, error) {
	sub := claim.Subscription
	channelID := strings.TrimSpace(sub.ChannelID)
	// Preserve the persisted pending row's channel_id so O(1) ingress lookup matches what register sends;
	// fall back to generating a UUID only for synthetic callers that left channel_id blank.
	if channelID == "" {
		var genErr error
		channelID, genErr = c.newChannelID()
		if genErr != nil {
			return c.recordStepFailure(ctx, sub, 0, genErr, "channel_id_generation_failed", now)
		}
	}
	channelToken, err := c.generateChannelTokenIfNeeded(lifecycle)
	// Abort before calling the provider if token entropy cannot be generated safely.
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "channel_token_generation_failed", now)
	}

	state, err := decodeSubscriptionState(sub.State)
	if err != nil {
		state = map[string]any{}
	}
	evalCtx := &webhookLifecycleEvalContext{
		webhook:      claim.Webhook,
		sub:          sub,
		lifecycle:    lifecycle,
		channelID:    channelID,
		channelToken: channelToken,
		remoteID:     sub.RemoteID,
		resourceID:   sub.ResourceID,
		state:        state,
		now:          now,
	}

	// Route app-owned useWebhook subscriptions exclusively through the sandboxed register hook;
	// executeAppHookRegister fails closed when no hook executor is wired.
	if hasAppRegisterHook(sub) {
		return c.handleAppHookRegistration(ctx, claim, lifecycle, channelID, channelToken, now)
	}

	// Execute prepare steps in declared order, skipping steps whose state keys are already populated
	// so registration retries or reconnect resumes preserve previously captured cursors.
	for _, step := range lifecycle.Prepare {
		if prepareStepAlreadySatisfied(step, evalCtx.state) {
			continue
		}
		status, body, execErr := c.executeBoundStep(ctx, evalCtx, step)
		if failure, failed := c.checkStepOutcome(ctx, sub, status, execErr, now); failed {
			return failure, ErrWebhookLifecycleFailed
		}
		if _, extractErr := extractStepResponse(body, step.Extract, evalCtx.state, now); extractErr != nil {
			return c.recordStepFailure(ctx, sub, 0, extractErr, "prepare_extract_failed", now)
		}
	}

	// Execute the mandatory remote register step using prepared state and generated channel material.
	status, body, execErr := c.executeBoundStep(ctx, evalCtx, lifecycle.Register)
	if failure, failed := c.checkStepOutcome(ctx, sub, status, execErr, now); failed {
		return failure, ErrWebhookLifecycleFailed
	}
	extracted, extractErr := extractStepResponse(body, lifecycle.Register.Extract, evalCtx.state, now)
	if extractErr != nil {
		return c.recordStepFailure(ctx, sub, 0, extractErr, "register_extract_failed", now)
	}

	secretCiphertext, err := c.encryptRegistrationSecret(lifecycle, channelToken, extracted.signingSecret)
	// Fail closed rather than activating a subscription whose verification secret cannot be encrypted.
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "secret_encrypt_failed", now)
	}

	stateJSON, err := marshalSubscriptionState(evalCtx.state)
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "state_encode_failed", now)
	}

	return c.commitSubscriptionRegistration(ctx, sub, lifecycle.Renewal, extracted.remoteID, extracted.resourceID, secretCiphertext, stateJSON, extracted.expiresAt, now)
}

// handleRenewal executes either in-place patch renewal or zero-downtime recreate rotation.
func (c *WebhookLifecycleCoordinator) handleRenewal(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (WebhookLifecycleResult, error) {
	// Non-expiring subscriptions require no periodic renewal work.
	if lifecycle.Renewal == nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeNoop}, nil
	}
	// Dispatch strictly on the closed renewal strategy declared in the contract.
	switch lifecycle.Renewal.Strategy {
	case webhooklifecycle.RenewalPatch:
		return c.handlePatchRenewal(ctx, claim, lifecycle, now)
	case webhooklifecycle.RenewalRecreate:
		return c.handleRecreateRotation(ctx, claim, lifecycle, now)
	default:
		return c.recordContractUnavailable(ctx, claim.Subscription, "renewal_strategy_unsupported", now)
	}
}

// handlePatchRenewal extends an existing remote subscription in place, falling back to
// recreate rotation if the provider reports 404/410 because the remote subscription vanished.
func (c *WebhookLifecycleCoordinator) handlePatchRenewal(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (WebhookLifecycleResult, error) {
	// Patch renewal requires a configured renew_step; treat omission as contract unavailable.
	if lifecycle.Renewal.RenewStep == nil {
		return c.recordContractUnavailable(ctx, claim.Subscription, "renew_step_missing", now)
	}
	sub := claim.Subscription
	state, err := decodeSubscriptionState(sub.State)
	if err != nil {
		state = map[string]any{}
	}
	evalCtx := &webhookLifecycleEvalContext{
		webhook:    claim.Webhook,
		sub:        sub,
		lifecycle:  lifecycle,
		channelID:  sub.ChannelID,
		remoteID:   sub.RemoteID,
		resourceID: sub.ResourceID,
		state:      state,
		now:        now,
	}

	status, body, execErr := c.executeBoundStep(ctx, evalCtx, *lifecycle.Renewal.RenewStep)
	// If the remote subscription disappeared on the provider, self-heal by recreating a fresh channel.
	if status == http.StatusNotFound || status == http.StatusGone {
		return c.handleRecreateRotation(ctx, claim, lifecycle, now)
	}
	if failure, failed := c.checkStepOutcome(ctx, sub, status, execErr, now); failed {
		return failure, ErrWebhookLifecycleFailed
	}
	extracted, extractErr := extractStepResponse(body, lifecycle.Renewal.RenewStep.Extract, evalCtx.state, now)
	if extractErr != nil {
		return c.recordStepFailure(ctx, sub, 0, extractErr, "renew_extract_failed", now)
	}

	expiresAt, nextActionAt := computeSubscriptionSchedule(lifecycle.Renewal, extracted.expiresAt, now)
	applied, commitErr := c.subStore.CompleteWebhookSubscriptionRenewal(ctx, sub.ID, sub.LeaseOwner, expiresAt, nextActionAt, now)
	if commitErr != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "renewal_commit_failed"}, ErrWebhookLifecycleFailed
	}
	// Another replica superseded this lease before commit completed.
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeRenewed}, nil
}

// handleRecreateRotation opens a fresh replacement channel while preserving the existing cursor state
// (skipping prepare), then atomically promotes the replacement and transitions the predecessor to draining.
func (c *WebhookLifecycleCoordinator) handleRecreateRotation(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (WebhookLifecycleResult, error) {
	sub := claim.Subscription
	newChannelID, err := c.newChannelID()
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "channel_id_generation_failed", now)
	}
	newChannelToken, err := c.generateChannelTokenIfNeeded(lifecycle)
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "channel_token_generation_failed", now)
	}

	// Carry forward persisted state (such as page_token) without re-running prepare so no deltas are skipped.
	state, err := decodeSubscriptionState(sub.State)
	if err != nil {
		state = map[string]any{}
	}

	var extracted extractedResponse
	var secretCiphertext []byte
	// Route app-owned useWebhook rotations (including 404/410 patch-renewal self-healing) through
	// the shared sandboxed register hook helper so executeBoundStep never bypasses hook enforcement.
	if hasAppRegisterHook(sub) {
		var failure WebhookLifecycleResult
		var hookErr error
		extracted, secretCiphertext, failure, hookErr = c.executeAppHookRegister(ctx, claim, lifecycle, newChannelID, newChannelToken, now)
		// Abort rotation and preserve classified failure/reconciliation state when the register hook fails.
		if hookErr != nil {
			return failure, hookErr
		}
	} else {
		evalCtx := &webhookLifecycleEvalContext{
			webhook:      claim.Webhook,
			sub:          sub,
			lifecycle:    lifecycle,
			channelID:    newChannelID,
			channelToken: newChannelToken,
			remoteID:     sub.RemoteID,
			resourceID:   sub.ResourceID,
			state:        state,
			now:          now,
		}
		status, body, execErr := c.executeBoundStep(ctx, evalCtx, lifecycle.Register)
		if failure, failed := c.checkStepOutcome(ctx, sub, status, execErr, now); failed {
			return failure, ErrWebhookLifecycleFailed
		}
		var extractErr error
		extracted, extractErr = extractStepResponse(body, lifecycle.Register.Extract, evalCtx.state, now)
		if extractErr != nil {
			return c.recordStepFailure(ctx, sub, 0, extractErr, "rotate_extract_failed", now)
		}
		secretCiphertext, err = c.encryptRegistrationSecret(lifecycle, newChannelToken, extracted.signingSecret)
		if err != nil {
			return c.recordStepFailure(ctx, sub, 0, err, "secret_encrypt_failed", now)
		}
	}

	expiresAt, nextActionAt := computeSubscriptionSchedule(lifecycle.Renewal, extracted.expiresAt, now)
	stateJSON, err := marshalSubscriptionState(state)
	if err != nil {
		return c.recordStepFailure(ctx, sub, 0, err, "state_encode_failed", now)
	}

	graceSeconds := webhooklifecycle.DefaultGraceWindowSeconds
	// Honor the contract's validated grace window when configured for recreate cutover.
	if lifecycle.Renewal != nil && lifecycle.Renewal.GraceWindowSeconds > 0 {
		graceSeconds = lifecycle.Renewal.GraceWindowSeconds
	}
	drainUntil := now.Add(time.Duration(graceSeconds) * time.Second)

	replacement := store.WebhookSubscription{
		WebhookID:              sub.WebhookID,
		ServiceID:              sub.ServiceID,
		ServiceVersionID:       sub.ServiceVersionID,
		BucketID:               sub.BucketID,
		AuthConnectionID:       sub.AuthConnectionID,
		UserRef:                sub.UserRef,
		Scope:                  sub.Scope,
		Status:                 store.WebhookSubscriptionStatusActive,
		ChannelID:              newChannelID,
		RemoteID:               extracted.remoteID,
		ResourceID:             extracted.resourceID,
		SecretCiphertext:       secretCiphertext,
		State:                  stateJSON,
		ExpiresAt:              expiresAt,
		NextActionAt:           nextActionAt,
		RegisteringAppFamilyID: sub.RegisteringAppFamilyID,
		RegisteringAppID:       sub.RegisteringAppID,
		RegisterHookEntryID:    sub.RegisterHookEntryID,
		RemoveHookEntryID:      sub.RemoveHookEntryID,
	}

	_, applied, rotateErr := c.subStore.RotateWebhookSubscription(ctx, sub.ID, sub.LeaseOwner, replacement, drainUntil, now)
	if rotateErr != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "rotation_commit_failed"}, ErrWebhookLifecycleFailed
	}
	// Another replica reclaimed the predecessor lease before rotation committed.
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeRotated}, nil
}

// handleDraining invokes the optional provider unregister hook after drain_until (treating 2xx/404/410
// as idempotent success) and finalizes the row as stopped with wiped secret material.
func (c *WebhookLifecycleCoordinator) handleDraining(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	now time.Time,
) (WebhookLifecycleResult, error) {
	sub := claim.Subscription
	// Route app-owned useWebhook subscriptions exclusively through their pinned registering_app_id
	// and remove_hook_entry_id; fail closed when no hook executor is wired instead of marking stopped.
	if hasAppRemoveHook(sub) {
		if c.hookExecutor == nil {
			failure, _ := c.recordDrainingFailure(ctx, sub, 0, errors.New("webhook hook executor is unavailable"), now)
			return failure, ErrWebhookLifecycleFailed
		}
		return c.handleAppHookRemoval(ctx, claim, now)
	}
	// Only invoke remote unregister when the contract declares it and a remote channel was actually created.
	if lifecycle.Unregister != nil && (strings.TrimSpace(sub.RemoteID) != "" || strings.TrimSpace(sub.ResourceID) != "") {
		// If the owning OAuth connection was already deleted (ON DELETE SET NULL), no provider token remains
		// to call unregister; transition cleanly to stopped instead of retrying indefinitely.
		if sub.Scope == webhooklifecycle.ScopeConnection && (sub.AuthConnectionID == nil || *sub.AuthConnectionID == uuid.Nil) {
			return c.finalizeStopped(ctx, sub, now)
		}

		state, err := decodeSubscriptionState(sub.State)
		if err != nil {
			state = map[string]any{}
		}
		evalCtx := &webhookLifecycleEvalContext{
			webhook:    claim.Webhook,
			sub:        sub,
			lifecycle:  lifecycle,
			channelID:  sub.ChannelID,
			remoteID:   sub.RemoteID,
			resourceID: sub.ResourceID,
			state:      state,
			now:        now,
		}
		status, _, execErr := c.executeBoundStep(ctx, evalCtx, *lifecycle.Unregister)
		// A connection deleted concurrently before the provider call cannot authenticate unregister; stop cleanly.
		if errors.Is(execErr, errWebhookLifecycleConnectionMissing) {
			return c.finalizeStopped(ctx, sub, now)
		}
		// Treat 2xx, 404, and 410 as idempotent teardown success; retry all other failures while staying draining.
		if !isUnregisterSuccess(status, execErr) {
			failure, _ := c.recordDrainingFailure(ctx, sub, status, execErr, now)
			return failure, ErrWebhookLifecycleFailed
		}
	}
	return c.finalizeStopped(ctx, sub, now)
}

// finalizeStopped commits the terminal stopped state and clears secret_ciphertext under lease CAS.
func (c *WebhookLifecycleCoordinator) finalizeStopped(ctx context.Context, sub store.WebhookSubscription, now time.Time) (WebhookLifecycleResult, error) {
	applied, err := c.subStore.MarkWebhookSubscriptionStopped(ctx, sub.ID, sub.LeaseOwner, now)
	if err != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "stop_commit_failed"}, ErrWebhookLifecycleFailed
	}
	// Another replica finalized or reclaimed the draining lease first.
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeStopped}, nil
}

// checkStepOutcome inspects one step's HTTP status and error, persisting classified retry or
// reconnect state when the step did not succeed.
func (c *WebhookLifecycleCoordinator) checkStepOutcome(
	ctx context.Context,
	sub store.WebhookSubscription,
	status int,
	execErr error,
	now time.Time,
) (WebhookLifecycleResult, bool) {
	// Any 2xx status with no execution error succeeds.
	if execErr == nil && status >= 200 && status < 300 {
		return WebhookLifecycleResult{}, false
	}
	result, _ := c.recordStepFailure(ctx, sub, status, execErr, "", now)
	return result, true
}

// recordStepFailure classifies provider, auth, contract, and network failures for primary
// (non-draining) lifecycle operations and persists backoff or reconnect_required under lease CAS.
func (c *WebhookLifecycleCoordinator) recordStepFailure(
	ctx context.Context,
	sub store.WebhookSubscription,
	status int,
	execErr error,
	explicitCode string,
	now time.Time,
) (WebhookLifecycleResult, error) {
	// Missing or invalid pinned OpenAPI contracts use the dedicated contract_unavailable classification.
	if errors.Is(execErr, ErrWebhookLifecycleContractUnavailable) {
		return c.recordContractUnavailable(ctx, sub, "operation_contract_unavailable", now)
	}
	// Connection-scoped 401/403 or foreground OAuth reconnect errors pause keep-alive until the user reconnects.
	var reconnectErr *ReconnectRequiredError
	if sub.Scope == webhooklifecycle.ScopeConnection && (errors.As(execErr, &reconnectErr) || status == http.StatusUnauthorized || status == http.StatusForbidden) {
		code := classifyReconnectFailureCode(status, reconnectErr)
		applied, err := c.subStore.RecordWebhookSubscriptionFailure(
			ctx, sub.ID, sub.LeaseOwner,
			store.WebhookSubscriptionStatusReconnectRequired,
			code, farFutureWebhookLifecycleActionAt, now,
		)
		if err != nil {
			return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "reconnect_state_write_failed"}, ErrWebhookLifecycleFailed
		}
		if !applied {
			return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
		}
		// Best-effort pause sibling subscriptions on the same dead OAuth connection.
		if sub.AuthConnectionID != nil && *sub.AuthConnectionID != uuid.Nil {
			_, _ = c.subStore.MarkConnectionWebhookSubscriptionsReconnectRequired(ctx, *sub.AuthConnectionID, code, now)
		}
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeReconnectRequired, FailureCode: code}, ErrWebhookLifecycleFailed
	}

	code := explicitCode
	// Derive a bounded, secret-free failure code when the caller did not pass a specific internal code.
	if code == "" {
		code = classifyLifecycleFailureCode(status, execErr)
	}
	delay := webhookLifecycleRetryDelay(sub.AttemptCount, status)
	applied, err := c.subStore.RecordWebhookSubscriptionFailure(
		ctx, sub.ID, sub.LeaseOwner,
		store.WebhookSubscriptionStatusRenewFailed,
		code, now.Add(delay), now,
	)
	if err != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "failure_state_write_failed"}, ErrWebhookLifecycleFailed
	}
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: code}, ErrWebhookLifecycleFailed
}

// recordDrainingFailure records an unregister failure while ALWAYS keeping status = draining so
// idx_fused_webhook_subs_primary is never violated when an active replacement channel exists.
func (c *WebhookLifecycleCoordinator) recordDrainingFailure(
	ctx context.Context,
	sub store.WebhookSubscription,
	status int,
	execErr error,
	now time.Time,
) (WebhookLifecycleResult, error) {
	code := classifyLifecycleFailureCode(status, execErr)
	delay := webhookLifecycleRetryDelay(sub.AttemptCount, status)
	applied, err := c.subStore.RecordWebhookSubscriptionFailure(
		ctx, sub.ID, sub.LeaseOwner,
		store.WebhookSubscriptionStatusDraining,
		code, now.Add(delay), now,
	)
	if err != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "drain_failure_write_failed"}, ErrWebhookLifecycleFailed
	}
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: code}, ErrWebhookLifecycleFailed
}

// recordContractUnavailable persists a bounded contract failure while preserving draining status
// for superseded rows so unique primary-subscription invariants remain intact.
func (c *WebhookLifecycleCoordinator) recordContractUnavailable(
	ctx context.Context,
	sub store.WebhookSubscription,
	code string,
	now time.Time,
) (WebhookLifecycleResult, error) {
	nextStatus := store.WebhookSubscriptionStatusRenewFailed
	// Superseded channels must stay in draining rather than re-entering the primary unique index.
	if sub.Status == store.WebhookSubscriptionStatusDraining {
		nextStatus = store.WebhookSubscriptionStatusDraining
	}
	applied, err := c.subStore.RecordWebhookSubscriptionFailure(
		ctx, sub.ID, sub.LeaseOwner,
		nextStatus, code, now.Add(defaultWebhookContractRetryDelay), now,
	)
	if err != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeContractUnavailable, FailureCode: code}, ErrWebhookLifecycleContractUnavailable
	}
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeContractUnavailable, FailureCode: code}, ErrWebhookLifecycleContractUnavailable
}

// webhookLifecycleEvalContext holds the non-mutated runtime inputs needed to evaluate one step's bindings.
type webhookLifecycleEvalContext struct {
	webhook        store.WorkspaceWebhook
	sub            store.WebhookSubscription
	lifecycle      *webhooklifecycle.Config
	channelID      string
	channelToken   string
	remoteID       string
	resourceID     string
	state          map[string]any
	now            time.Time
	resourceLoaded bool
	resource       *store.ConnectionResource
}

// executeBoundStep resolves one step's closed parameter bindings and executes its pinned operation.
func (c *WebhookLifecycleCoordinator) executeBoundStep(
	ctx context.Context,
	evalCtx *webhookLifecycleEvalContext,
	step webhooklifecycle.OperationStep,
) (int, json.RawMessage, error) {
	params, err := c.buildStepParams(ctx, evalCtx, step.Bindings)
	// Binding resolution errors stop execution before any provider request is sent.
	if err != nil {
		return 0, nil, err
	}
	return c.executeOperation(ctx, evalCtx.webhook, evalCtx.sub, step.OperationID, params)
}

// buildStepParams evaluates every declared ParameterBinding into Engine's dispatcher params map.
func (c *WebhookLifecycleCoordinator) buildStepParams(
	ctx context.Context,
	evalCtx *webhookLifecycleEvalContext,
	bindings []webhooklifecycle.ParameterBinding,
) (map[string]any, error) {
	params := make(map[string]any, len(bindings))
	for _, binding := range bindings {
		val, present, err := c.evaluateBindingValue(ctx, evalCtx, binding.Value, binding.Optional)
		if err != nil {
			return nil, fmt.Errorf("evaluate binding %s.%s: %w", binding.Location, binding.Name, err)
		}
		// Skip absent optional bindings cleanly without writing null/empty placeholders.
		if !present {
			continue
		}
		if err := assignStepParam(params, binding.Location, binding.Name, val); err != nil {
			return nil, err
		}
	}
	return params, nil
}

// evaluateBindingValue recursively resolves typed literals and closed ${webhook.*}/${resource.*} references.
func (c *WebhookLifecycleCoordinator) evaluateBindingValue(
	ctx context.Context,
	evalCtx *webhookLifecycleEvalContext,
	raw any,
	optional bool,
) (any, bool, error) {
	// Strings pass through the closed webhooklifecycle expression parser; composite values recurse.
	switch typed := raw.(type) {
	case string:
		return c.evaluateStringBinding(ctx, evalCtx, typed, optional)
	case map[string]any:
		out := make(map[string]any, len(typed))
		for key, item := range typed {
			resolved, present, err := c.evaluateBindingValue(ctx, evalCtx, item, optional)
			if err != nil {
				return nil, false, err
			}
			if present {
				out[key] = resolved
			}
		}
		return out, true, nil
	case []any:
		out := make([]any, 0, len(typed))
		for _, item := range typed {
			resolved, present, err := c.evaluateBindingValue(ctx, evalCtx, item, optional)
			if err != nil {
				return nil, false, err
			}
			if present {
				out = append(out, resolved)
			}
		}
		return out, true, nil
	default:
		// Native scalar and []string literals pass through unchanged.
		return typed, true, nil
	}
}

// evaluateStringBinding evaluates one whole-value string literal or closed lifecycle expression.
func (c *WebhookLifecycleCoordinator) evaluateStringBinding(
	ctx context.Context,
	evalCtx *webhookLifecycleEvalContext,
	raw string,
	optional bool,
) (any, bool, error) {
	expr, err := webhooklifecycle.ParseExpression(raw)
	if err != nil {
		return nil, false, err
	}
	// Route exclusively on the closed expression kind returned by webhooklifecycle.ParseExpression.
	switch expr.Kind {
	case webhooklifecycle.SourceLiteral:
		return expr.Raw, true, nil
	case webhooklifecycle.SourceWebhook:
		return evaluateWebhookField(evalCtx, expr.Field, optional)
	case webhooklifecycle.SourceWebhookParam:
		return evaluateWebhookParam(evalCtx, expr.Key, optional)
	case webhooklifecycle.SourceWebhookState:
		return evaluateWebhookState(evalCtx, expr.Key, optional)
	case webhooklifecycle.SourceConnectionResource:
		return c.evaluateConnectionResource(ctx, evalCtx, expr.SourcePath, optional)
	default:
		return nil, false, errors.New("unsupported lifecycle binding expression")
	}
}

// evaluateWebhookField resolves one built-in ${webhook.<field>} runtime value while preserving native JSON types.
func evaluateWebhookField(evalCtx *webhookLifecycleEvalContext, field string, optional bool) (any, bool, error) {
	switch field {
	case webhooklifecycle.WebhookFieldCallbackURL:
		return requiredOrOptionalString(evalCtx.webhook.CallbackURL, optional, "callback_url")
	case webhooklifecycle.WebhookFieldChannelID:
		return requiredOrOptionalString(evalCtx.channelID, optional, "channel_id")
	case webhooklifecycle.WebhookFieldChannelToken:
		return requiredOrOptionalString(evalCtx.channelToken, optional, "channel_token")
	case webhooklifecycle.WebhookFieldRemoteID:
		return requiredOrOptionalString(evalCtx.remoteID, optional, "remote_id")
	case webhooklifecycle.WebhookFieldResourceID:
		return requiredOrOptionalString(evalCtx.resourceID, optional, "resource_id")
	case webhooklifecycle.WebhookFieldEvents:
		events := managedWebhookEvents(evalCtx.webhook.ManagedConfig)
		// Optional event lists can be omitted when empty; required event lists still pass a non-nil slice.
		if len(events) == 0 && optional {
			return nil, false, nil
		}
		return events, true, nil
	case webhooklifecycle.WebhookFieldTTLSeconds:
		ttl := requestedTTLSeconds(evalCtx.lifecycle.Renewal)
		if ttl <= 0 {
			if optional {
				return nil, false, nil
			}
			return nil, false, errors.New("requested_ttl_seconds is not configured")
		}
		return ttl, true, nil
	case webhooklifecycle.WebhookFieldExpiresAtMs:
		ttl := requestedTTLSeconds(evalCtx.lifecycle.Renewal)
		if ttl <= 0 {
			if optional {
				return nil, false, nil
			}
			return nil, false, errors.New("requested_ttl_seconds is not configured")
		}
		return evalCtx.now.Add(time.Duration(ttl) * time.Second).UnixMilli(), true, nil
	case webhooklifecycle.WebhookFieldExpiresAtRFC3339:
		ttl := requestedTTLSeconds(evalCtx.lifecycle.Renewal)
		if ttl <= 0 {
			if optional {
				return nil, false, nil
			}
			return nil, false, errors.New("requested_ttl_seconds is not configured")
		}
		return evalCtx.now.Add(time.Duration(ttl) * time.Second).UTC().Format(time.RFC3339), true, nil
	default:
		return nil, false, fmt.Errorf("unsupported webhook field %q", field)
	}
}

// evaluateWebhookParam resolves ${webhook.params.<key>} from managed_config.params, falling back
// to the lifecycle contract's declared input default when present.
func evaluateWebhookParam(evalCtx *webhookLifecycleEvalContext, key string, optional bool) (any, bool, error) {
	// Explicit apply-time params take precedence over contract defaults.
	if evalCtx.webhook.ManagedConfig != nil && evalCtx.webhook.ManagedConfig.Params != nil {
		if val, ok := evalCtx.webhook.ManagedConfig.Params[key]; ok && val != nil {
			return val, true, nil
		}
	}
	// Fall back to the declared non-secret input default when the config omitted this key.
	for _, input := range evalCtx.lifecycle.Inputs {
		if input.Name == key && input.Default != nil {
			return input.Default, true, nil
		}
	}
	if optional {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("required lifecycle param %q is missing", key)
}

// evaluateWebhookState resolves ${webhook.state.<key>} from the subscription's non-secret state map.
func evaluateWebhookState(evalCtx *webhookLifecycleEvalContext, key string, optional bool) (any, bool, error) {
	if evalCtx.state != nil {
		if val, ok := evalCtx.state[key]; ok && val != nil {
			// Treat blank string cursors as missing so prepare/register never sends an empty pageToken.
			if str, isStr := val.(string); !isStr || str != "" {
				return val, true, nil
			}
		}
	}
	if optional {
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("required lifecycle state key %q is missing", key)
}

// evaluateConnectionResource lazily loads the connection's active ConnectionResource and resolves
// ${resource.provider_resource_id}, ${resource.base_url}, or ${resource.metadata.<key>}.
func (c *WebhookLifecycleCoordinator) evaluateConnectionResource(
	ctx context.Context,
	evalCtx *webhookLifecycleEvalContext,
	sourcePath string,
	optional bool,
) (any, bool, error) {
	// Workspace-scoped subscriptions have no connected user resource and must fail closed.
	if evalCtx.lifecycle.Scope != webhooklifecycle.ScopeConnection {
		return nil, false, errors.New("resource bindings require connection scope")
	}
	resource, err := c.loadEvalConnectionResource(ctx, evalCtx)
	if err != nil {
		return nil, false, err
	}
	if resource == nil {
		if optional {
			return nil, false, nil
		}
		return nil, false, errors.New("connection resource is unavailable")
	}
	switch sourcePath {
	case "provider_resource_id":
		return requiredOrOptionalString(resource.ProviderResourceID, optional, "provider_resource_id")
	case "base_url":
		return requiredOrOptionalString(resource.BaseURL, optional, "base_url")
	default:
		key := strings.TrimPrefix(sourcePath, "metadata.")
		// Only declared metadata.<key> paths can read from resource.MetadataJSON.
		if key == sourcePath || key == "" {
			return nil, false, errors.New("invalid connection resource path")
		}
		res := gjson.GetBytes(resource.MetadataJSON, key)
		if !res.Exists() || res.Type == gjson.Null {
			if optional {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("connection resource metadata key %q is missing", key)
		}
		return res.Value(), true, nil
	}
}

// loadEvalConnectionResource caches the connection's resource lookup across bindings within one step.
func (c *WebhookLifecycleCoordinator) loadEvalConnectionResource(ctx context.Context, evalCtx *webhookLifecycleEvalContext) (*store.ConnectionResource, error) {
	if evalCtx.resourceLoaded {
		return evalCtx.resource, nil
	}
	evalCtx.resourceLoaded = true
	if c.db == nil || evalCtx.sub.AuthConnectionID == nil || *evalCtx.sub.AuthConnectionID == uuid.Nil {
		return nil, nil
	}
	resource, _, err := c.db.GetConnectionResourceForExecution(ctx, *evalCtx.sub.AuthConnectionID, nil)
	if err != nil {
		return nil, fmt.Errorf("load connection resource: %w", err)
	}
	evalCtx.resource = resource
	return resource, nil
}

// assignStepParam maps one evaluated binding onto the Engine dispatcher's parameter shape.
func assignStepParam(params map[string]any, location, name string, value any) error {
	switch location {
	case webhooklifecycle.BindingLocationPath, webhooklifecycle.BindingLocationQuery:
		params[name] = value
		return nil
	case webhooklifecycle.BindingLocationHeader:
		headers, ok := params["_headers"].(map[string]any)
		// Group header bindings under Engine's reserved _headers slot so they never leak into JSON bodies.
		if !ok {
			headers = map[string]any{}
			params["_headers"] = headers
		}
		headers[name] = fmt.Sprint(value)
		return nil
	case webhooklifecycle.BindingLocationBody:
		return setNestedBodyParam(params, name, value)
	default:
		return fmt.Errorf("unsupported binding location %q", location)
	}
}

// setNestedBodyParam inserts value at a flat field name, dot path, or JSON pointer inside params.
func setNestedBodyParam(params map[string]any, path string, value any) error {
	segments := splitBodyBindingPath(path)
	if len(segments) == 0 {
		return errors.New("body binding path is empty")
	}
	current := params
	// Walk intermediate map segments, creating nested objects on demand.
	for i := 0; i < len(segments)-1; i++ {
		segment := segments[i]
		existing, exists := current[segment]
		if !exists {
			next := map[string]any{}
			current[segment] = next
			current = next
			continue
		}
		next, ok := existing.(map[string]any)
		// Fail closed if an earlier binding wrote a scalar at the same prefix path.
		if !ok {
			return fmt.Errorf("body binding path conflict at %q", segment)
		}
		current = next
	}
	current[segments[len(segments)-1]] = value
	return nil
}

// splitBodyBindingPath parses either RFC 6901 JSON Pointer (/a/b) or dot notation (a.b).
func splitBodyBindingPath(path string) []string {
	if strings.HasPrefix(path, "/") {
		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part == "" {
				continue
			}
			// Decode JSON Pointer escapes per RFC 6901 (~1 -> /, ~0 -> ~).
			unescaped := strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
			out = append(out, unescaped)
		}
		return out
	}
	if strings.Contains(path, ".") {
		parts := strings.Split(path, ".")
		out := make([]string, 0, len(parts))
		for _, part := range parts {
			if part != "" {
				out = append(out, part)
			}
		}
		return out
	}
	if path == "" {
		return nil
	}
	return []string{path}
}

// executeOperation dispatches one pinned operation either via the injected test executor or via
// Engine's pinned OpenAPI contract, credential resolver, and HTTP dispatcher.
func (c *WebhookLifecycleCoordinator) executeOperation(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	operationID string,
	params map[string]any,
) (int, json.RawMessage, error) {
	// Test suites can inject a deterministic executor to exercise full state transitions without sockets.
	if c.operationExecutor != nil {
		return c.operationExecutor(ctx, webhook, sub, operationID, params)
	}
	return c.executePinnedOperation(ctx, webhook, sub, operationID, params)
}

// webhookSubscriptionAppID extracts the pinned registering app UUID from sub when present.
func webhookSubscriptionAppID(sub store.WebhookSubscription) uuid.UUID {
	// Managed non-app webhooks carry no RegisteringAppID and return uuid.Nil.
	if sub.RegisteringAppID == nil {
		return uuid.Nil
	}
	return *sub.RegisteringAppID
}

// webhookSubscriptionFamilyID extracts the pinned registering app family UUID from sub when present.
func webhookSubscriptionFamilyID(sub store.WebhookSubscription) uuid.UUID {
	// Managed non-app webhooks carry no RegisteringAppFamilyID and return uuid.Nil.
	if sub.RegisteringAppFamilyID == nil {
		return uuid.Nil
	}
	return *sub.RegisteringAppFamilyID
}

// executePinnedOperation loads the exact pinned service-version operation, applies any Manifest v2
// service/operation execution policy overlay, resolves workspace or connected OAuth credentials, and calls Dispatcher.
func (c *WebhookLifecycleCoordinator) executePinnedOperation(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	operationID string,
	params map[string]any,
) (int, json.RawMessage, error) {
	// Fail closed when either the outbound HTTP dispatcher or store dependency is uninitialized.
	if c.dispatcher == nil || c.db == nil {
		return 0, nil, ErrWebhookLifecycleFailed
	}
	contractStore, ok := c.db.(webhookLifecycleContractStore)
	// Refuse execution when the backing store cannot resolve pinned local OpenAPI contracts.
	if !ok {
		return 0, nil, ErrWebhookLifecycleContractUnavailable
	}
	serviceVersionID := webhook.ServiceVersionID
	// Prefer the subscription's pinned service_version_id so draining V1 subscriptions execute against V1 contracts after webhook upgrades to V2.
	if sub.ServiceVersionID != uuid.Nil {
		serviceVersionID = sub.ServiceVersionID
	}
	metadata, err := contractStore.GetServiceContractMetadata(ctx, webhook.ServiceID, serviceVersionID)
	// Missing service metadata prevents safe URL/auth construction; fail closed as contract unavailable.
	if err != nil || metadata == nil {
		return 0, nil, ErrWebhookLifecycleContractUnavailable
	}
	endpoint, err := contractStore.GetServiceContractEndpointByName(ctx, webhook.ServiceID, serviceVersionID, operationID)
	// Lifecycle hooks may only call exact pinned operations present in this service version.
	if err != nil || endpoint == nil {
		return 0, nil, ErrWebhookLifecycleContractUnavailable
	}

	execPolicy := manifestOperationExecutionPolicyForApp(ctx, webhookSubscriptionAppID(sub))
	effectiveMeta, policyErr := applyManifestServiceMetadataPolicy(ctx, c.db, metadata, *endpoint, serviceVersionID.String(), execPolicy)
	// Abort before allocating network calls when Manifest v2 headers, timeout, retry, or AuthPolicy fail validation.
	if policyErr != nil {
		return 0, nil, policyErr
	}
	ctx, cancelExecution, _ := contextWithExecutionPolicyTimeout(ctx, effectiveMeta.TimeoutMs, trace.SpanFromContext(ctx))
	defer cancelExecution()

	srv := fusedToService(effectiveMeta)
	obj := fusedToIntegrationObject(effectiveMeta, *endpoint)
	// Lifecycle and hydration control their own paging; disable dispatcher auto-pagination so cursors stay intact.
	obj.Pagination = nil

	credentials, bucketValues, err := c.resolveOperationCredentials(ctx, webhook, sub, serviceVersionID, effectiveMeta, endpoint, obj, execPolicy)
	// Abort before dispatching outbound HTTP traffic when credential or binding resolution fails.
	if err != nil {
		return 0, nil, err
	}

	collector := &webhookLifecycleResponseCollector{}
	status, execErr := c.dispatcher.ExecuteStream(ctx, srv, obj, params, credentials, bucketValues, collector)
	// Prefer the observed stream status if ExecuteStream returned zero alongside an error.
	if status == 0 && collector.status != 0 {
		status = collector.status
	}
	return status, bytes.Clone(collector.body.Bytes()), execErr
}

// resolveOperationCredentials resolves either per-connection OAuth credentials (with proactive
// foreground refresh) or workspace bucket static credentials, enforcing Manifest v2 BucketRef,
// AuthPolicy, and DynamicHeaders for Unified App webhook lifecycle calls.
func (c *WebhookLifecycleCoordinator) resolveOperationCredentials(
	ctx context.Context,
	webhook store.WorkspaceWebhook,
	sub store.WebhookSubscription,
	serviceVersionID uuid.UUID,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	obj *models.IntegrationObject,
	execPolicy *ManifestOperationExecutionPolicy,
) (map[string]any, []store.BucketValue, error) {
	bucketID := sub.BucketID
	// Fall back to the webhook's pinned managed_bucket_id when the subscription row leaves bucket_id unset.
	if bucketID == uuid.Nil && webhook.ManagedBucketID != nil {
		bucketID = *webhook.ManagedBucketID
	}
	// Resolve and verify live owner bucket.use permission when Manifest v2 pins a per-service BucketRef.
	if execPolicy != nil && strings.TrimSpace(execPolicy.BucketRef) != "" {
		resolvedBucketID, bucketErr := ResolveAndAuthorizeManifestBucketRef(
			ctx,
			c.db,
			webhook.AccountID,
			webhookSubscriptionFamilyID(sub),
			webhookSubscriptionAppID(sub),
			uuid.Nil,
			execPolicy.BucketRef,
			false,
		)
		// Abort before reading secrets if the per-service BucketRef is missing or unauthorized.
		if bucketErr != nil {
			return nil, nil, bucketErr
		}
		bucketID = resolvedBucketID
	}
	credentials := map[string]any{}
	// Record the effective bucket ID for downstream fallback connection scoping.
	if bucketID != uuid.Nil {
		credentials["fused_bucket_id"] = bucketID.String()
	}
	authType := ""
	authName := ""
	// Seed initial auth selectors from ManagedConfig when present on the webhook row.
	if webhook.ManagedConfig != nil {
		authType = strings.TrimSpace(webhook.ManagedConfig.AuthType)
		authName = strings.TrimSpace(webhook.ManagedConfig.AuthName)
	}
	// Forward non-empty ManagedConfig auth type into credentials before AuthPolicy conflict validation runs.
	if authType != "" {
		credentials["fused_auth_type"] = authType
	}
	// Forward non-empty ManagedConfig auth scheme name into credentials before AuthPolicy conflict validation runs.
	if authName != "" {
		credentials["fused_auth_name"] = authName
	}
	// Enforce Manifest v2 service AuthPolicy compatibility and populate default auth selectors.
	if execPolicy != nil {
		updatedCreds, filteredReqs, authErr := applyManifestAuthPolicyWithRequirements(credentials, metadata.AuthConfigs, obj.SecurityRequirements, execPolicy)
		// Reject lifecycle execution when ManagedConfig conflicts with the service's pinned AuthPolicy.
		if authErr != nil {
			return nil, nil, authErr
		}
		credentials = updatedCreds
		authType = credentialString(credentials, credentialKeyFusedAuthType)
		authName = credentialString(credentials, credentialKeyFusedAuthName)
		// Narrow per-call IntegrationObject security requirements to the policy-permitted schemes.
		if filteredReqs != nil {
			obj.SecurityRequirements = filteredReqs
		}
	}

	var resource *store.ConnectionResource
	// Resolve credentials strictly according to the subscription's declared scope.
	if sub.Scope == webhooklifecycle.ScopeConnection {
		var err error
		resource, err = c.resolveConnectionCredentials(ctx, sub, bucketID, metadata, endpoint, authName, credentials)
		// Stop before request construction if the user connection is missing, expired, or unrefreshable.
		if err != nil {
			return nil, nil, err
		}
		// Ensure the loaded user connection's scheme remains within the policy-permitted AuthConfigs.
		if execPolicy != nil && policyHasAuthSelector(execPolicy) {
			slotPermitted := false
			for _, cfg := range metadata.AuthConfigs {
				if credentialString(credentials, cfg.Name) != "" {
					slotPermitted = true
					break
				}
			}
			// Reject connections bound to a scheme disallowed by the service's Manifest v2 AuthPolicy.
			if !slotPermitted {
				return nil, nil, fmt.Errorf("webhook connection auth scheme is not permitted by service authPolicy")
			}
		}
	} else {
		resolver := &secretResolver{db: c.db, masterKey: c.masterKey, refreshCoordinator: c.authRefresh}
		// Load static secrets strictly from the resolved bucket using the narrowed AuthConfigs and requirements.
		if err := resolver.mergeStoredSecrets(ctx, bucketID, webhook.ServiceID, credentials, metadata.AuthConfigs, obj.SecurityRequirements); err != nil {
			return nil, nil, err
		}
	}

	bucketValues, err := c.resolveWorkspaceConnectionBindings(ctx, webhook.ServiceID, serviceVersionID, bucketID, authType, endpoint.Name, resource)
	// Propagate connection-profile binding resolution errors so misconfigured tenant hosts never dispatch blindly.
	if err != nil {
		return nil, nil, err
	}
	// Resolve Manifest v2 DynamicHeaders (${bucket.values.*}, ${bucket.secrets.*}, ${resource.*}) in Go.
	if execPolicy != nil && len(execPolicy.DynamicHeaders) > 0 {
		resolver := &secretResolver{db: c.db, masterKey: c.masterKey, refreshCoordinator: c.authRefresh}
		dynValues, dynErr := resolver.resolveManifestDynamicHeaders(ctx, bucketID, CredentialRequest{
			AccountID:        webhook.AccountID,
			AppID:            webhookSubscriptionAppID(sub),
			ServiceID:        webhook.ServiceID,
			ServiceVersionID: serviceVersionID,
		}, credentials, execPolicy.DynamicHeaders)
		// Fail closed when any templated dynamic header is missing or fails validation.
		if dynErr != nil {
			return nil, nil, dynErr
		}
		bucketValues = append(bucketValues, dynValues...)
	}
	return credentials, bucketValues, nil
}

// resolveConnectionCredentials loads the user's OAuth connection, refreshes it if due, decrypts
// its access token, and injects token and optional resource metadata into credentials.
func (c *WebhookLifecycleCoordinator) resolveConnectionCredentials(
	ctx context.Context,
	sub store.WebhookSubscription,
	bucketID uuid.UUID,
	metadata *fusedobject.ServiceMetadata,
	endpoint *fusedobject.Endpoint,
	managedAuthName string,
	credentials map[string]any,
) (*store.ConnectionResource, error) {
	// Missing auth_connection_id indicates the user's connection was removed (ON DELETE SET NULL).
	if sub.AuthConnectionID == nil || *sub.AuthConnectionID == uuid.Nil {
		return nil, errWebhookLifecycleConnectionMissing
	}
	conn, err := c.loadAuthConnection(ctx, *sub.AuthConnectionID, bucketID)
	if err != nil {
		return nil, err
	}
	if conn == nil {
		return nil, errWebhookLifecycleConnectionMissing
	}
	// Stop immediately when the connection is already known to require interactive reconnection.
	if conn.RefreshState == reconnectRequiredCode {
		return nil, newReconnectRequiredError(conn, stableReconnectFailureCode(conn))
	}
	// Proactively refresh near-expiry or expired access tokens before hitting the provider API.
	if c.authRefresh != nil {
		fresh, refreshErr := c.authRefresh.ensureForegroundConnectionFresh(ctx, conn)
		if refreshErr != nil {
			return nil, refreshErr
		}
		conn = fresh
	}
	token, err := decryptAuthConnectionAccessToken(c.masterKey, conn)
	if err != nil {
		return nil, errors.New("failed to decrypt connected auth token")
	}
	slotName := strings.TrimSpace(conn.AuthName)
	// Fall back to managed config or operation default auth name if the connection row omitted it.
	if slotName == "" {
		slotName = managedAuthName
	}
	if slotName == "" {
		slotName = defaultConnectedAuthName(metadata.AuthConfigs, endpoint.SecurityRequirements)
	}
	credentials["fused_connection_id"] = conn.ID.String()
	injectConnectedToken(credentials, slotName, token)

	resource, _, resErr := c.db.GetConnectionResourceForExecution(ctx, conn.ID, nil)
	// Resource lookup failures abort dispatch rather than routing to an unintended host.
	if resErr != nil {
		return nil, fmt.Errorf("resolve connection resource: %w", resErr)
	}
	if resource != nil {
		credentials["fused_resource_id"] = resource.ID.String()
		credentials["fused_resource_base_url"] = resource.BaseURL
		credentials["fused_resource_type"] = resource.ResourceType
		credentials["fused_resource_provider_id"] = resource.ProviderResourceID
		credentials["fused_resource_metadata"] = append([]byte(nil), resource.MetadataJSON...)
	}
	return resource, nil
}

// loadAuthConnection loads one connection by ID using either the refresh store capability or bucket lookup.
func (c *WebhookLifecycleCoordinator) loadAuthConnection(ctx context.Context, connectionID, bucketID uuid.UUID) (*store.AuthConnection, error) {
	if refreshStore, ok := c.db.(store.AuthConnectionRefreshStore); ok {
		conn, err := refreshStore.GetAuthConnectionByID(ctx, connectionID)
		if err != nil {
			return nil, err
		}
		// Enforce bucket ownership even on direct ID lookups so cross-bucket credentials cannot be mixed.
		if conn != nil && bucketID != uuid.Nil && conn.BucketID != bucketID {
			return nil, errWebhookLifecycleConnectionMissing
		}
		return conn, nil
	}
	if bucketID == uuid.Nil {
		return nil, errWebhookLifecycleConnectionMissing
	}
	return c.db.GetAuthConnectionByIDForBuckets(ctx, connectionID, []uuid.UUID{bucketID})
}

// resolveWorkspaceConnectionBindings applies any reviewed workspace connection profile bindings
// (such as dynamic tenant base_url or required headers) to pinned lifecycle operations.
func (c *WebhookLifecycleCoordinator) resolveWorkspaceConnectionBindings(
	ctx context.Context,
	serviceID, serviceVersionID, bucketID uuid.UUID,
	authType, operationID string,
	resource *store.ConnectionResource,
) ([]store.BucketValue, error) {
	bindingStore, ok := c.db.(webhookLifecycleBindingStore)
	// Skip binding resolution when the store lacks binding support or no bucket is bound.
	if !ok || bucketID == uuid.Nil {
		return nil, nil
	}
	bindings, err := bindingStore.ListWorkspaceBindingsForExecution(ctx, bucketID, serviceID, serviceVersionID, authType, operationID)
	// Fail closed on database errors when reading workspace connection profile bindings.
	if err != nil {
		return nil, fmt.Errorf("load workspace bindings: %w", err)
	}
	// Avoid allocating resource templates when no bindings target this operation.
	if len(bindings) == 0 {
		return nil, nil
	}
	rbResource := requestbinding.Resource{}
	// Populate dynamic resource attributes only when a connected tenant resource was resolved.
	if resource != nil {
		rbResource.ProviderResourceID = resource.ProviderResourceID
		rbResource.BaseURL = resource.BaseURL
		rbResource.MetadataJSON = resource.MetadataJSON
	}
	return requestbinding.Resolve(bindings, rbResource, bucketID)
}

// webhookLifecycleResponseCollector captures bounded provider response bytes and status codes
// from Dispatcher.ExecuteStream, permitting both JSON and empty (204) responses.
type webhookLifecycleResponseCollector struct {
	statusCapture
	body bytes.Buffer
}

// Send appends response body chunks up to maxPhysicalJSONResponseBytes.
func (collector *webhookLifecycleResponseCollector) Send(chunk []byte) error {
	if collector.err != nil {
		return collector.err
	}
	// Reject oversized provider responses to protect worker memory.
	if len(chunk) > maxPhysicalJSONResponseBytes-collector.body.Len() {
		collector.body.Reset()
		collector.err = ErrPhysicalResponseTooLarge
		return collector.err
	}
	_, err := collector.body.Write(chunk)
	return err
}

// SendStatus records the HTTP status emitted by the provider.
func (collector *webhookLifecycleResponseCollector) SendStatus(status int) error {
	return collector.captureStatus(status)
}

// SendResponseContract records the HTTP status while ignoring media family so 204 teardowns succeed.
func (collector *webhookLifecycleResponseCollector) SendResponseContract(status int, _ string) error {
	return collector.captureStatus(status)
}

// extractedResponse carries parsed identifiers, optional expiry, and optional provider signing secret.
type extractedResponse struct {
	remoteID      string
	resourceID    string
	signingSecret string
	expiresAt     *time.Time
}

// extractStepResponse parses declared ResponseExtract paths from a step's JSON response body
// and merges any extracted state_paths into state.
func extractStepResponse(
	body json.RawMessage,
	extract *webhooklifecycle.ResponseExtract,
	state map[string]any,
	now time.Time,
) (extractedResponse, error) {
	if extract == nil {
		return extractedResponse{}, nil
	}
	var out extractedResponse
	if extract.RemoteIDPath != "" {
		res := extractJSONPath(body, extract.RemoteIDPath)
		if res.Exists() && res.Type != gjson.Null {
			out.remoteID = strings.TrimSpace(res.String())
		}
	}
	if extract.ResourceIDPath != "" {
		res := extractJSONPath(body, extract.ResourceIDPath)
		if res.Exists() && res.Type != gjson.Null {
			out.resourceID = strings.TrimSpace(res.String())
		}
	}
	if extract.SigningSecretPath != "" {
		res := extractJSONPath(body, extract.SigningSecretPath)
		if res.Exists() && res.Type != gjson.Null {
			out.signingSecret = res.String()
		}
	}
	if extract.ExpiresAtPath != "" {
		res := extractJSONPath(body, extract.ExpiresAtPath)
		// Parse expiry only when the provider included the field; callers fall back to DefaultTTLSeconds otherwise.
		if res.Exists() && res.Type != gjson.Null && strings.TrimSpace(res.String()) != "" {
			parsed, err := parseExtractedExpiry(res, extract.ExpiresAtFormat, now)
			if err != nil {
				return extractedResponse{}, err
			}
			out.expiresAt = parsed
		}
	}
	for stateKey, responsePath := range extract.StatePaths {
		res := extractJSONPath(body, responsePath)
		if res.Exists() && res.Type != gjson.Null {
			state[stateKey] = res.Value()
		}
	}
	return out, nil
}

// extractJSONPath normalizes JSONPath ($.) and JSON Pointer (/) syntax onto gjson's dot query syntax.
func extractJSONPath(body json.RawMessage, path string) gjson.Result {
	query := strings.TrimSpace(path)
	if strings.HasPrefix(query, "$.") {
		query = strings.TrimPrefix(query, "$.")
	} else if strings.HasPrefix(query, "/") {
		segments := splitBodyBindingPath(query)
		query = strings.Join(segments, ".")
	}
	return gjson.GetBytes(body, query)
}

// parseExtractedExpiry converts a provider timestamp or TTL into UTC time according to format.
func parseExtractedExpiry(res gjson.Result, format webhooklifecycle.ExpiryFormat, now time.Time) (*time.Time, error) {
	switch format {
	case webhooklifecycle.ExpiryRFC3339:
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(res.String()))
		if err != nil {
			return nil, fmt.Errorf("parse rfc3339 expires_at: %w", err)
		}
		utc := parsed.UTC()
		return &utc, nil
	case webhooklifecycle.ExpiryUnixSeconds:
		secs, err := parseInt64Result(res)
		if err != nil {
			return nil, fmt.Errorf("parse unix_seconds expires_at: %w", err)
		}
		utc := time.Unix(secs, 0).UTC()
		return &utc, nil
	case webhooklifecycle.ExpiryUnixMillis:
		ms, err := parseInt64Result(res)
		if err != nil {
			return nil, fmt.Errorf("parse unix_millis expires_at: %w", err)
		}
		utc := time.UnixMilli(ms).UTC()
		return &utc, nil
	case webhooklifecycle.ExpiryTTLSeconds:
		ttl, err := parseInt64Result(res)
		if err != nil || ttl <= 0 {
			return nil, errors.New("parse ttl_seconds expires_at: must be a positive integer")
		}
		utc := now.Add(time.Duration(ttl) * time.Second).UTC()
		return &utc, nil
	default:
		return nil, fmt.Errorf("unsupported expires_at_format %q", format)
	}
}

// parseInt64Result accepts both JSON numbers and numeric decimal strings (such as Drive's expiration ms).
func parseInt64Result(res gjson.Result) (int64, error) {
	trimmed := strings.TrimSpace(res.String())
	// Try exact base-10 integer parsing first so large millisecond timestamps never lose float64 precision.
	if parsed, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		return parsed, nil
	}
	if res.Type == gjson.Number {
		return res.Int(), nil
	}
	return 0, errors.New("value is not a valid integer")
}

// computeSubscriptionSchedule derives effective expires_at (falling back to contract TTL when omitted)
// and schedules next_action_at safely ahead of expiry without creating hot renewal loops.
func computeSubscriptionSchedule(renewal *webhooklifecycle.RenewalConfig, extractedExpiry *time.Time, now time.Time) (*time.Time, time.Time) {
	// Non-expiring subscriptions park at farFutureWebhookLifecycleActionAt so due scans skip them.
	if renewal == nil {
		return extractedExpiry, farFutureWebhookLifecycleActionAt
	}
	expiresAt := extractedExpiry
	// Fall back to default_ttl_seconds (or requested_ttl_seconds) when the provider omitted an explicit expiry.
	if expiresAt == nil {
		ttl := renewal.DefaultTTLSeconds
		if ttl <= 0 {
			ttl = renewal.RequestedTTLSeconds
		}
		if ttl > 0 {
			fallback := now.Add(time.Duration(ttl) * time.Second).UTC()
			expiresAt = &fallback
		}
	}
	if expiresAt == nil {
		return nil, farFutureWebhookLifecycleActionAt
	}
	nextActionAt := expiresAt.Add(-time.Duration(renewal.RenewBeforeSeconds) * time.Second).UTC()
	minNext := now.Add(minWebhookRenewalScheduleLead).UTC()
	// Clamp next_action_at forward so an unexpectedly short provider TTL cannot cause a tight loop.
	if nextActionAt.Before(minNext) {
		nextActionAt = minNext
	}
	return expiresAt, nextActionAt
}

// encryptRegistrationSecret encrypts the channel_token (for channel_token verification) or the
// provider-returned signing_secret (for inherited verification with dynamic secret capture).
func (c *WebhookLifecycleCoordinator) encryptRegistrationSecret(
	lifecycle *webhooklifecycle.Config,
	channelToken, signingSecret string,
) ([]byte, error) {
	// Channel-token verification authenticates incoming pings using the Engine-generated channel_token.
	if lifecycle.Verify != nil && lifecycle.Verify.Mode == webhooklifecycle.VerifyChannelToken {
		return EncryptWebhookSubscriptionSecret(c.masterKey, channelToken)
	}
	// Inherited verification encrypts any provider-returned signing secret (e.g. whsec_...) when extracted.
	if signingSecret != "" {
		return EncryptWebhookSubscriptionSecret(c.masterKey, signingSecret)
	}
	return nil, nil
}

// generateChannelTokenIfNeeded produces a 256-bit base64url token only when verify.mode == channel_token.
func (c *WebhookLifecycleCoordinator) generateChannelTokenIfNeeded(lifecycle *webhooklifecycle.Config) (string, error) {
	if lifecycle.Verify == nil || lifecycle.Verify.Mode != webhooklifecycle.VerifyChannelToken {
		return "", nil
	}
	return c.newChannelToken()
}

// newChannelID allocates a UUIDv4 channel identifier using the configured entropy reader.
func (c *WebhookLifecycleCoordinator) newChannelID() (string, error) {
	reader := c.randomReader
	if reader == nil {
		reader = rand.Reader
	}
	id, err := uuid.NewRandomFromReader(reader)
	if err != nil {
		return "", fmt.Errorf("generate channel id: %w", err)
	}
	return id.String(), nil
}

// newChannelToken allocates a 32-byte URL-safe random token for per-channel ingress verification.
func (c *WebhookLifecycleCoordinator) newChannelToken() (string, error) {
	reader := c.randomReader
	if reader == nil {
		reader = rand.Reader
	}
	buf := make([]byte, webhookChannelTokenByteLength)
	if _, err := io.ReadFull(reader, buf); err != nil {
		return "", fmt.Errorf("generate channel token: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// normalizeLifecycleContract clones, normalizes, and validates a workspace webhook's lifecycle policy
// without mutating the caller's struct.
func normalizeLifecycleContract(raw *webhooklifecycle.Config) (*webhooklifecycle.Config, bool) {
	if raw == nil {
		return nil, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil, false
	}
	var cloned webhooklifecycle.Config
	if err := json.Unmarshal(encoded, &cloned); err != nil {
		return nil, false
	}
	if err := webhooklifecycle.NormalizeAndValidate(&cloned); err != nil {
		return nil, false
	}
	return &cloned, true
}

// prepareStepAlreadySatisfied reports whether every state key produced by step is already present
// in state so retries and reconnects preserve previously captured cursors.
func prepareStepAlreadySatisfied(step webhooklifecycle.OperationStep, state map[string]any) bool {
	if step.Extract == nil || len(step.Extract.StatePaths) == 0 {
		return false
	}
	for key := range step.Extract.StatePaths {
		val, ok := state[key]
		if !ok || val == nil {
			return false
		}
		if str, isStr := val.(string); isStr && strings.TrimSpace(str) == "" {
			return false
		}
	}
	return true
}

// decodeSubscriptionState decodes the persisted non-secret JSON state object into a mutable map.
func decodeSubscriptionState(raw json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return map[string]any{}, nil
	}
	out := map[string]any{}
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// marshalSubscriptionState serializes a non-secret state map as canonical JSON object bytes.
func marshalSubscriptionState(state map[string]any) (json.RawMessage, error) {
	if len(state) == 0 {
		return json.RawMessage("{}"), nil
	}
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(encoded), nil
}

// isUnregisterSuccess treats HTTP 2xx, 404, and 410 as idempotent teardown completion.
func isUnregisterSuccess(status int, execErr error) bool {
	if status == http.StatusNotFound || status == http.StatusGone {
		return true
	}
	return execErr == nil && status >= 200 && status < 300
}

// webhookLifecycleRetryDelay maps attempt_count to the capped 1m->5m->15m->1h->6h backoff schedule,
// using at least 1h for non-auth 4xx configuration errors.
func webhookLifecycleRetryDelay(attemptCount, status int) time.Duration {
	idx := attemptCount
	if idx < 0 {
		idx = 0
	}
	if idx >= len(webhookLifecycleBackoffSchedule) {
		idx = len(webhookLifecycleBackoffSchedule) - 1
	}
	delay := webhookLifecycleBackoffSchedule[idx]
	// Non-auth client errors (400/422/etc., excluding 429 rate limits) back off slower to avoid request storms.
	if status >= 400 && status < 500 && status != http.StatusTooManyRequests && delay < defaultWebhookClientErrorMinDelay {
		delay = defaultWebhookClientErrorMinDelay
	}
	return delay
}

// classifyReconnectFailureCode produces a stable, bounded failure code for OAuth reconnect pauses.
func classifyReconnectFailureCode(status int, reconnectErr *ReconnectRequiredError) string {
	if reconnectErr != nil && strings.TrimSpace(reconnectErr.Reason) != "" {
		return reconnectErr.Reason
	}
	if status == http.StatusForbidden {
		return "provider_forbidden"
	}
	return "provider_unauthorized"
}

// classifyLifecycleFailureCode produces a stable, secret-free failure code from status or error type.
func classifyLifecycleFailureCode(status int, execErr error) string {
	switch {
	case status == http.StatusTooManyRequests:
		return "provider_rate_limited"
	case status >= 500:
		return "provider_server_error"
	case status == http.StatusUnauthorized:
		return "provider_unauthorized"
	case status == http.StatusForbidden:
		return "provider_forbidden"
	case status >= 400 && status < 500:
		return "provider_client_error"
	case errors.Is(execErr, context.DeadlineExceeded):
		return "provider_timeout"
	case errors.Is(execErr, context.Canceled):
		return "context_canceled"
	default:
		return "provider_request_failed"
	}
}

// requiredOrOptionalString enforces presence on required string fields while letting optional fields skip cleanly.
func requiredOrOptionalString(value string, optional bool, name string) (any, bool, error) {
	if value == "" {
		if optional {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("required lifecycle field %q is empty", name)
	}
	return value, true, nil
}

// managedWebhookEvents returns a defensive copy of managed.events or an empty slice.
func managedWebhookEvents(cfg *store.WebhookManagedConfig) []string {
	if cfg == nil || len(cfg.Events) == 0 {
		return []string{}
	}
	return append([]string(nil), cfg.Events...)
}

// requestedTTLSeconds returns the configured requested or default renewal TTL in seconds.
func requestedTTLSeconds(renewal *webhooklifecycle.RenewalConfig) int64 {
	if renewal == nil {
		return 0
	}
	if renewal.RequestedTTLSeconds > 0 {
		return renewal.RequestedTTLSeconds
	}
	return renewal.DefaultTTLSeconds
}

// hasAppRegisterHook reports whether the subscription carries immutable app-owned register hook pins.
func hasAppRegisterHook(sub store.WebhookSubscription) bool {
	return sub.RegisteringAppID != nil && *sub.RegisteringAppID != uuid.Nil &&
		sub.RegisterHookEntryID != nil && strings.TrimSpace(*sub.RegisterHookEntryID) != ""
}

// hasAppRemoveHook reports whether the subscription carries immutable app-owned remove hook pins.
func hasAppRemoveHook(sub store.WebhookSubscription) bool {
	return sub.RegisteringAppID != nil && *sub.RegisteringAppID != uuid.Nil &&
		sub.RemoveHookEntryID != nil && strings.TrimSpace(*sub.RemoveHookEntryID) != ""
}

// commitSubscriptionRegistration computes renewal timing and commits an active registration
// under lease CAS so legacy and app-hook registration paths share identical commit invariants.
func (c *WebhookLifecycleCoordinator) commitSubscriptionRegistration(
	ctx context.Context,
	sub store.WebhookSubscription,
	renewal *webhooklifecycle.RenewalConfig,
	remoteID, resourceID string,
	secretCiphertext []byte,
	stateJSON json.RawMessage,
	extractedExpiry *time.Time,
	now time.Time,
) (WebhookLifecycleResult, error) {
	expiresAt, nextActionAt := computeSubscriptionSchedule(renewal, extractedExpiry, now)
	applied, commitErr := c.subStore.CompleteWebhookSubscriptionRegistration(
		ctx, sub.ID, sub.LeaseOwner,
		remoteID, resourceID, secretCiphertext, stateJSON,
		expiresAt, nextActionAt, now,
	)
	// Surface storage failures as retryable transient failures without advancing state.
	if commitErr != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: "registration_commit_failed"}, ErrWebhookLifecycleFailed
	}
	// Another replica reclaimed the lease before commit completed.
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeRegistered}, nil
}

// executeAppHookRegister dispatches a Manifest v2 webhook_register hook for initial registration,
// scheduled recreate rotation, and 404/410 patch-renewal self-healing while enforcing Engine-owned
// callback URLs, Go-side secret extraction/scrubbing, and fail-closed hookExecutor checks.
func (c *WebhookLifecycleCoordinator) executeAppHookRegister(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	channelID, channelToken string,
	now time.Time,
) (extractedResponse, []byte, WebhookLifecycleResult, error) {
	sub := claim.Subscription
	// Fail closed when no hook executor is wired so legacy contract execution never runs instead.
	if c.hookExecutor == nil {
		failure, err := c.recordStepFailure(ctx, sub, 0, errors.New("webhook hook executor is unavailable"), "webhook_hook_executor_unavailable", now)
		return extractedResponse{}, nil, failure, err
	}
	callbackURL := strings.TrimSpace(claim.Webhook.CallbackURL)
	// Refuse to register without an Engine-owned callback URL so JS can never supply its own endpoint.
	if callbackURL == "" {
		failure, err := c.recordStepFailure(ctx, sub, 0, errors.New("callback URL is required"), "callback_url_missing", now)
		return extractedResponse{}, nil, failure, err
	}
	var secretPaths []string
	// Extract and scrub signing secrets in Go whenever the contract declares a secret path.
	if lifecycle.Register.Extract != nil && strings.TrimSpace(lifecycle.Register.Extract.SigningSecretPath) != "" {
		secretPaths = []string{strings.TrimSpace(lifecycle.Register.Extract.SigningSecretPath)}
	}
	hookSub := sub
	hookSub.ChannelID = channelID
	// Keep SealRequested explicitly false; Engine never permits weakening Go-owned secret extraction.
	res, err := c.hookExecutor.RegisterWebhookHook(ctx, WebhookLifecycleHookRegisterRequest{
		Webhook:           claim.Webhook,
		Subscription:      hookSub,
		CallbackURL:       callbackURL,
		Events:            managedWebhookEvents(claim.Webhook.ManagedConfig),
		Scope:             string(sub.Scope),
		ChannelID:         channelID,
		ChannelToken:      channelToken,
		SecretPaths:       secretPaths,
		SealRequested:     false,
		DispatchOperation: c.executeOperation,
	})
	// Flag ambiguous timeouts/transport failures during register so workers never blindly re-POST register.
	if res.Ambiguous || (res.StatusCode == 0 && IsAmbiguousRegisterError(err)) {
		code := strings.TrimSpace(res.ErrorCode)
		if code == "" {
			code = "register_outcome_ambiguous"
		}
		failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, code, now)
		return extractedResponse{}, nil, failure, parkErr
	}
	// Treat post-2xx failures (such as secret extraction errors) as reconciliation_required
	// because the remote subscription already exists and retrying would create duplicates.
	if err != nil {
		code := strings.TrimSpace(res.ErrorCode)
		if code == "" {
			// Distinguish secret extraction/ambiguity failures explicitly for operator review.
			switch {
			case errors.Is(err, ErrWebhookSecretMissing):
				code = "webhook_secret_missing"
			case errors.Is(err, ErrWebhookSecretAmbiguous):
				code = "webhook_secret_ambiguous"
			}
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 || errors.Is(err, ErrWebhookSecretMissing) || errors.Is(err, ErrWebhookSecretAmbiguous) {
			if code == "" {
				code = "register_post_commit_failed"
			}
			failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, code, now)
			return extractedResponse{}, nil, failure, parkErr
		}
		failure, failErr := c.recordStepFailure(ctx, sub, res.StatusCode, err, code, now)
		return extractedResponse{}, nil, failure, failErr
	}
	// Missing remote_id after a successful register hook leaves remote state uncertain; pause for reconciliation.
	if strings.TrimSpace(res.RemoteID) == "" {
		failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, "register_remote_id_missing", now)
		return extractedResponse{}, nil, failure, parkErr
	}
	// Require a single extracted signing secret whenever the contract declares secret extraction;
	// pause for reconciliation instead of blindly re-POSTing register.
	signingSecret := ""
	if len(secretPaths) > 0 {
		if len(res.ExtractedSecrets) == 0 || strings.TrimSpace(res.ExtractedSecrets[0]) == "" {
			failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, "webhook_secret_missing", now)
			return extractedResponse{}, nil, failure, parkErr
		}
		if len(res.ExtractedSecrets) > 1 {
			failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, "webhook_secret_ambiguous", now)
			return extractedResponse{}, nil, failure, parkErr
		}
		signingSecret = res.ExtractedSecrets[0]
	}
	secretCiphertext, encErr := c.encryptRegistrationSecret(lifecycle, channelToken, signingSecret)
	// Encryption failure after remote registration succeeded must not re-POST register automatically.
	if encErr != nil {
		failure, parkErr := c.recordAmbiguousRegistration(ctx, sub, "secret_encrypt_failed", now)
		return extractedResponse{}, nil, failure, parkErr
	}
	return extractedResponse{
		remoteID:      res.RemoteID,
		resourceID:    res.ResourceID,
		signingSecret: signingSecret,
		expiresAt:     res.ExpiresAt,
	}, secretCiphertext, WebhookLifecycleResult{}, nil
}

// handleAppHookRegistration executes a Manifest v2 webhook_register hook with Engine-enforced
// callback URL, event scope, and mandatory Go-side secret extraction and scrubbing.
func (c *WebhookLifecycleCoordinator) handleAppHookRegistration(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	lifecycle *webhooklifecycle.Config,
	channelID, channelToken string,
	now time.Time,
) (WebhookLifecycleResult, error) {
	sub := claim.Subscription
	extracted, secretCiphertext, failure, err := c.executeAppHookRegister(ctx, claim, lifecycle, channelID, channelToken, now)
	// Propagate classified hook failure or reconciliation-pause outcomes without committing active status.
	if err != nil {
		return failure, err
	}
	stateJSON := sub.State
	// Ensure persisted jsonb state is always a valid object.
	if len(stateJSON) == 0 {
		stateJSON = json.RawMessage("{}")
	}
	return c.commitSubscriptionRegistration(ctx, sub, lifecycle.Renewal, extracted.remoteID, extracted.resourceID, secretCiphertext, stateJSON, extracted.expiresAt, now)
}

// handleAppHookRemoval executes a Manifest v2 webhook_remove hook pinned strictly to the
// subscription's original registering_app_id, remove_hook_entry_id, and remote_id.
func (c *WebhookLifecycleCoordinator) handleAppHookRemoval(
	ctx context.Context,
	claim store.WebhookSubscriptionClaim,
	now time.Time,
) (WebhookLifecycleResult, error) {
	sub := claim.Subscription
	// Nothing remote exists to remove if initial registration never returned a remote_id.
	if strings.TrimSpace(sub.RemoteID) == "" {
		return c.finalizeStopped(ctx, sub, now)
	}
	// If the owning OAuth connection is already deleted, pause with cleanup_blocked_reason rather
	// than granting silent cleanup privileges or spinning forever.
	if sub.Scope == webhooklifecycle.ScopeConnection && (sub.AuthConnectionID == nil || *sub.AuthConnectionID == uuid.Nil) {
		return c.recordCleanupBlocked(ctx, sub, "credential_revoked", "provider_unauthorized", now)
	}
	res, err := c.hookExecutor.RemoveWebhookHook(ctx, WebhookLifecycleHookRemoveRequest{
		Webhook:              claim.Webhook,
		Subscription:         sub,
		RegisteringAppID:     *sub.RegisteringAppID,
		RemoveHookEntryID:    strings.TrimSpace(*sub.RemoveHookEntryID),
		RemoteSubscriptionID: strings.TrimSpace(sub.RemoteID),
		DispatchOperation:    c.executeOperation,
	})
	var reconnectErr *ReconnectRequiredError
	// Stop blind retries and record cleanup_blocked_reason whenever auth is revoked, expired, or denied (401/403).
	if res.Blocked || res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden ||
		errors.Is(err, errWebhookLifecycleConnectionMissing) || errors.As(err, &reconnectErr) {
		reason := strings.TrimSpace(res.CleanupBlockedReason)
		// Default to a bounded block reason when the hook executor did not supply one.
		if reason == "" {
			if res.StatusCode == http.StatusForbidden {
				reason = "provider_forbidden"
			} else {
				reason = "credential_revoked"
			}
		}
		code := strings.TrimSpace(res.ErrorCode)
		// Derive a bounded failure code when the hook executor left it blank.
		if code == "" {
			code = classifyLifecycleFailureCode(res.StatusCode, err)
		}
		return c.recordCleanupBlocked(ctx, sub, reason, code, now)
	}
	// Treat 2xx, 404, and 410 as idempotent teardown completion.
	if isUnregisterSuccess(res.StatusCode, err) {
		return c.finalizeStopped(ctx, sub, now)
	}
	failure, _ := c.recordDrainingFailure(ctx, sub, res.StatusCode, err, now)
	return failure, ErrWebhookLifecycleFailed
}

// recordParkedFailure persists a far-future paused failure under lease CAS using either the
// dedicated app-lifecycle store method or the fallback WebhookSubscriptionStore transition,
// preventing blind retry loops for cleanup-blocked and ambiguous-registration outcomes.
func (c *WebhookLifecycleCoordinator) recordParkedFailure(
	ctx context.Context,
	sub store.WebhookSubscription,
	fallbackStatus store.WebhookSubscriptionStatus,
	code, writeFailCode string,
	outcome WebhookLifecycleOutcome,
	persist func(store.WebhookSubscriptionAppLifecycleStore) (bool, error),
	logMessage string,
	logAttrs []any,
	now time.Time,
) (WebhookLifecycleResult, error) {
	var applied bool
	var err error
	// Prefer the specialized app-lifecycle store column writes when supported by the adapter.
	if appStore, ok := c.db.(store.WebhookSubscriptionAppLifecycleStore); ok {
		applied, err = persist(appStore)
	} else {
		applied, err = c.subStore.RecordWebhookSubscriptionFailure(
			ctx, sub.ID, sub.LeaseOwner,
			fallbackStatus,
			code, farFutureWebhookLifecycleActionAt, now,
		)
	}
	// Report persistence errors as transient failures so the lease can be retried cleanly.
	if err != nil {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeTransientFailure, FailureCode: writeFailCode}, ErrWebhookLifecycleFailed
	}
	// Another replica superseded this lease before the parked status could commit.
	if !applied {
		return WebhookLifecycleResult{Outcome: WebhookLifecycleOutcomeLeaseContended, FailureCode: "lease_contended"}, nil
	}
	slog.WarnContext(ctx, logMessage, logAttrs...)
	return WebhookLifecycleResult{Outcome: outcome, FailureCode: code}, ErrWebhookLifecycleFailed
}

// recordCleanupBlocked pauses draining retries after credential revocation, persists
// cleanup_blocked_reason, and emits a bounded secret-free warning event.
func (c *WebhookLifecycleCoordinator) recordCleanupBlocked(
	ctx context.Context,
	sub store.WebhookSubscription,
	reason, code string,
	now time.Time,
) (WebhookLifecycleResult, error) {
	return c.recordParkedFailure(
		ctx, sub, store.WebhookSubscriptionStatusDraining, code, "cleanup_blocked_write_failed",
		WebhookLifecycleOutcomeCleanupBlocked,
		func(appStore store.WebhookSubscriptionAppLifecycleStore) (bool, error) {
			return appStore.RecordWebhookSubscriptionCleanupBlocked(ctx, sub.ID, sub.LeaseOwner, reason, code, now)
		},
		"Webhook subscription cleanup blocked; retries paused pending operator review",
		[]any{
			slog.String("subscription_id", sub.ID.String()),
			slog.String("webhook_id", sub.WebhookID.String()),
			slog.String("cleanup_blocked_reason", reason),
			slog.String("failure_code", code),
		},
		now,
	)
}

// recordAmbiguousRegistration pauses automatic register retries after an uncertain transport
// or post-2xx failure so operators reconcile remote state instead of creating duplicate subscriptions.
func (c *WebhookLifecycleCoordinator) recordAmbiguousRegistration(
	ctx context.Context,
	sub store.WebhookSubscription,
	code string,
	now time.Time,
) (WebhookLifecycleResult, error) {
	return c.recordParkedFailure(
		ctx, sub, store.WebhookSubscriptionStatusRenewFailed, code, "ambiguous_register_write_failed",
		WebhookLifecycleOutcomeReconciliationRequired,
		func(appStore store.WebhookSubscriptionAppLifecycleStore) (bool, error) {
			return appStore.RecordWebhookSubscriptionAmbiguousRegistration(ctx, sub.ID, sub.LeaseOwner, code, now)
		},
		"Webhook registration outcome ambiguous; automatic retries paused for reconciliation",
		[]any{
			slog.String("subscription_id", sub.ID.String()),
			slog.String("webhook_id", sub.WebhookID.String()),
			slog.String("failure_code", code),
		},
		now,
	)
}

// IsAmbiguousRegisterError identifies transport timeouts, EOFs, and connection resets where a
// remote register POST may have succeeded even though no HTTP response was received.
func IsAmbiguousRegisterError(err error) bool {
	// Clean nil errors represent completed responses with known HTTP status codes.
	if err == nil {
		return false
	}
	// Standard context deadline and unexpected stream termination errors leave remote creation ambiguous.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "eof") ||
		strings.Contains(lower, "connection reset") ||
		strings.Contains(lower, "broken pipe")
}

// recordWebhookLifecycleSpan attaches only bounded, secret-free attributes to the lifecycle span.
func recordWebhookLifecycleSpan(span trace.Span, sub store.WebhookSubscription, result WebhookLifecycleResult) {
	span.SetAttributes(
		attribute.String("webhook_id", sub.WebhookID.String()),
		attribute.String("subscription_id", sub.ID.String()),
		attribute.String("scope", string(sub.Scope)),
		attribute.String("initial_status", string(sub.Status)),
		attribute.String("webhook.lifecycle.outcome", string(result.Outcome)),
		attribute.String("webhook.lifecycle.failure_code", result.FailureCode),
	)
	// Report completed or harmless coordination outcomes as OK; record operational failures as span errors.
	switch result.Outcome {
	case WebhookLifecycleOutcomeRegistered,
		WebhookLifecycleOutcomeRenewed,
		WebhookLifecycleOutcomeRotated,
		WebhookLifecycleOutcomeStopped,
		WebhookLifecycleOutcomeLeaseContended,
		WebhookLifecycleOutcomeNoop:
		span.SetStatus(codes.Ok, string(result.Outcome))
	default:
		span.SetStatus(codes.Error, string(result.Outcome))
		slog.Warn("Webhook lifecycle step did not complete",
			slog.String("webhook_id", sub.WebhookID.String()),
			slog.String("subscription_id", sub.ID.String()),
			slog.String("outcome", string(result.Outcome)),
			slog.String("failure_code", result.FailureCode),
		)
	}
}
