package api

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Usefused/engine/internal/engine"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

const (
	maxRuntimeExecuteBodyBytes  = 1 << 20
	maxRuntimeRerunBodyBytes    = 4096
	maxRuntimeIdempotencyKeyLen = 256
	maxRuntimeWaitSeconds       = 30
	defaultRuntimeReceiptCap    = 4096
	defaultRuntimeReceiptTTL    = 24 * time.Hour
	defaultAsyncRunTimeout      = 2 * time.Minute
	defaultReceiptWriteTimeout  = 5 * time.Second
	runtimeReadHandleHexLen     = 64

	runtimeStatusQueued        = "queued"
	runtimeStatusPending       = "pending"
	runtimeStatusRunning       = "running"
	runtimeStatusCompleted      = "completed"
	runtimeStatusFailed         = "failed"
	runtimeStatusIndeterminate  = "indeterminate"
	runtimeStatusActionRequired = "action_required"
)

var (
	errRuntimeIdempotencyConflict    = store.ErrExecutionIdempotencyConflict
	errRuntimeExecutionInProgress    = store.ErrExecutionInProgress
	errRuntimeExecutionIndeterminate = store.ErrExecutionIndeterminate
)

// RuntimePaginationRequest is the wire payload for optional caller pagination ceilings on POST /v1/execute.
type RuntimePaginationRequest struct {
	MaxPages int `json:"max_pages"`
}

// RuntimeExecuteRequest matches @fused/runtime's POST /v1/execute JSON body contract.
type RuntimeExecuteRequest struct {
	Operation  string                          `json:"operation"`
	Input      json.RawMessage                 `json:"input,omitempty"`
	Selector   *sandbox.TokenExecutionSelector `json:"selector,omitempty"`
	Pagination *RuntimePaginationRequest       `json:"pagination,omitempty"`
}

// RuntimeExecutionErrorDetail carries bounded, secret-free error metadata matching runtime-types.ts.
type RuntimeExecutionErrorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message,omitempty"`
	Retryable *bool  `json:"retryable,omitempty"`
}

// RuntimeExecutionReceipt is the canonical execution envelope returned by POST /v1/execute,
// GET /v1/executions/{id}, and POST /v1/executions/{id}/rerun, matching runtime-types.ts.
// Internal control-plane attribution fields (BucketID, TokenID, ParentTokenID, AuthConnectionID)
// are retained in memory and durable storage for operator log lookup (`fused-cli logs <execution-id>`)
// without leaking control-plane identifiers on every runtime or LLM response.
type RuntimeExecutionReceipt struct {
	ExecutionID      uuid.UUID                    `json:"execution_id"`
	Operation        string                       `json:"operation"`
	Kind             string                       `json:"kind,omitempty"`
	Status           string                       `json:"status"`
	StatusCode       int                          `json:"status_code,omitempty"`
	Output           json.RawMessage              `json:"output,omitempty"`
	ActionRequired   *RuntimeActionRequired       `json:"action_required,omitempty"`
	Error            *RuntimeExecutionErrorDetail `json:"error,omitempty"`
	ReadHandle       string                       `json:"read_handle,omitempty"`
	BucketID         *uuid.UUID                   `json:"-"`
	TokenID          uuid.UUID                    `json:"-"`
	ParentTokenID    *uuid.UUID                   `json:"-"`
	AuthConnectionID *uuid.UUID                   `json:"-"`
	IdempotencyKey   string                       `json:"idempotency_key,omitempty"`
	Replayed         bool                         `json:"replayed,omitempty"`
	Attempt          int                          `json:"attempt,omitempty"`
	CreatedAt        string                       `json:"created_at"`
	CompletedAt      string                       `json:"completed_at,omitempty"`
}

// RuntimeReceiptStore abstracts bounded in-memory receipt storage (for fast unit tests) and durable
// PostgreSQL execution request storage (for cross-replica Idempotency-Key deduplication and async polling).
type RuntimeReceiptStore interface {
	ReserveOrReplay(ctx context.Context, entry *storedRuntimeExecution) (*RuntimeExecutionReceipt, bool, error)
	// RecordCompleted persists one already-settled execution log record (such as an unkeyed synchronous native read)
	// so every execution_id remains inspectable via control-plane logs without adding pre-dispatch reservation overhead.
	RecordCompleted(ctx context.Context, entry *storedRuntimeExecution)
	Delete(ctx context.Context, executionID uuid.UUID)
	ReleaseIdempotency(ctx context.Context, executionID uuid.UUID)
	MarkRunning(ctx context.Context, executionID uuid.UUID)
	Complete(
		ctx context.Context,
		executionID uuid.UUID,
		status string,
		statusCode int,
		output json.RawMessage,
		actionRequired *RuntimeActionRequired,
		bucketID *uuid.UUID,
		authConnID *uuid.UUID,
		errDetail *RuntimeExecutionErrorDetail,
		providerLatencyMs *int,
		completedAt time.Time,
	) (RuntimeExecutionReceipt, bool)
	GetForPrincipal(ctx context.Context, executionID uuid.UUID, identity auth.ExecutionTokenIdentity, readHandleHash string) (*storedRuntimeExecution, error)
	Snapshot(ctx context.Context, executionID uuid.UUID) (RuntimeExecutionReceipt, bool)
}

var _ RuntimeReceiptStore = (*RuntimeExecutionReceiptStore)(nil)
var _ RuntimeReceiptStore = (*PostgresRuntimeReceiptStore)(nil)

// TokenRuntimeHandlerDeps bundles dependencies for the single workspace execution runtime HTTP routes.
type TokenRuntimeHandlerDeps struct {
	Validator auth.ExecutionTokenValidator
	Executor  *sandbox.TokenRuntimeExecutor
	Receipts  RuntimeReceiptStore
	Connect   *RuntimeConnectService
	Now       func() time.Time
}

// runtimeIdempotencyKey scopes idempotency deduplication strictly to one caller principal,
// resolved bucket + binding scope fingerprint, canonical operation, and Idempotency-Key.
type runtimeIdempotencyKey struct {
	principalID      uuid.UUID
	scopeFingerprint string
	operation        string
	key              string
}

// storedRuntimeExecution retains one bounded execution receipt alongside its principal owner,
// bucket/binding scope fingerprint, hashed read handle, canonical rerun inputs, and O(1) eviction node.
type storedRuntimeExecution struct {
	receipt             RuntimeExecutionReceipt
	principalID         uuid.UUID
	grantID             *uuid.UUID
	transport           string
	scopeFingerprint    string
	readHandleHash      string
	resolvedKind        sandbox.FlatCatalogKind
	resolvedVersion     string
	resolvedServiceSlug string
	resolvedServiceID   uuid.UUID
	requestHash         string
	canonicalInput      []byte
	requestInput        map[string]any
	requestSelector     sandbox.TokenExecutionSelector
	requestPagination   *engine.PaginationIntent
	providerLatencyMs   *int
	orderElem           *list.Element
	done                chan struct{}
	expiresAt           time.Time
}

// RuntimeExecutionReceiptStore keeps a thread-safe, capacity- and TTL-bounded index of execution
// receipts and per-(principal_id, scope_fingerprint, operation, idempotency_key) deduplication records.
type RuntimeExecutionReceiptStore struct {
	maxEntries int
	ttl        time.Duration
	now        func() time.Time

	mu            sync.RWMutex
	byID          map[uuid.UUID]*storedRuntimeExecution
	byIdempotency map[runtimeIdempotencyKey]uuid.UUID
	order         *list.List
}

// NewRuntimeExecutionReceiptStore constructs a bounded execution receipt store with default capacity and retention.
func NewRuntimeExecutionReceiptStore(maxEntries int, ttl time.Duration, now func() time.Time) *RuntimeExecutionReceiptStore {
	// Apply safe positive default capacity when omitted.
	if maxEntries <= 0 {
		maxEntries = defaultRuntimeReceiptCap
	}
	// Apply safe positive default retention TTL when omitted.
	if ttl <= 0 {
		ttl = defaultRuntimeReceiptTTL
	}
	// Default to wall clock when callers omit an injectable clock.
	if now == nil {
		now = time.Now
	}
	return &RuntimeExecutionReceiptStore{
		maxEntries:    maxEntries,
		ttl:           ttl,
		now:           now,
		byID:          make(map[uuid.UUID]*storedRuntimeExecution),
		byIdempotency: make(map[runtimeIdempotencyKey]uuid.UUID),
		order:         list.New(),
	}
}

// ReserveOrReplay atomically looks up an existing idempotency record for (principalID, scopeFingerprint, operation, key)
// or reserves a new execution slot, enforcing payload conflict, in-progress conflict, and indeterminate fence semantics.
func (s *RuntimeExecutionReceiptStore) ReserveOrReplay(
	_ context.Context,
	entry *storedRuntimeExecution,
) (existing *RuntimeExecutionReceipt, replayed bool, err error) {
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(now)

	idemKey := entry.receipt.IdempotencyKey
	// Check existing idempotency binding strictly within this principal, bucket/binding scope, and canonical operation.
	if idemKey != "" {
		lookup := runtimeIdempotencyKey{
			principalID:      entry.principalID,
			scopeFingerprint: entry.scopeFingerprint,
			operation:        entry.receipt.Operation,
			key:              idemKey,
		}
		// Look up any existing execution already reserved for this scoped idempotency tuple.
		if existingID, ok := s.byIdempotency[lookup]; ok {
			// Verify the target receipt still exists before replaying or checking hash conflict.
			if rec, exists := s.byID[existingID]; exists {
				// Reject key reuse across logically different request inputs or pinned versions fail-closed.
				if rec.requestHash != entry.requestHash {
					return nil, false, errRuntimeIdempotencyConflict
				}
				// Reject concurrent retries while the reserved execution is still queued or running.
				if rec.receipt.Status == runtimeStatusQueued || rec.receipt.Status == runtimeStatusPending || rec.receipt.Status == runtimeStatusRunning {
					return nil, false, errRuntimeExecutionInProgress
				}
				// Never replay or overwrite an indeterminate side-effect fence.
				if rec.receipt.Status == runtimeStatusIndeterminate {
					return nil, false, errRuntimeExecutionIndeterminate
				}
				copied := cloneRuntimeReceipt(rec.receipt)
				copied.Replayed = true
				copied.ReadHandle = ""
				return &copied, true, nil
			}
			delete(s.byIdempotency, lookup)
		}
	}

	// Enforce strict O(maxEntries) memory ceiling by evicting the oldest completed/failed receipt,
	// skipping active (queued/pending/running) and indeterminate fences to match evictExpiredLocked.
	for len(s.byID) >= s.maxEntries && s.order.Len() > 0 {
		var victimID uuid.UUID
		var foundVictim bool
		for elem := s.order.Front(); elem != nil; {
			next := elem.Next()
			candID, _ := elem.Value.(uuid.UUID)
			rec, exists := s.byID[candID]
			// Prune orphaned list nodes defensively while scanning for an evictable receipt.
			if !exists {
				s.order.Remove(elem)
				elem = next
				continue
			}
			// Never evict active or indeterminate side-effect fences under capacity pressure.
			if isProtectedRuntimeFenceStatus(rec.receipt.Status) {
				elem = next
				continue
			}
			victimID = candID
			foundVictim = true
			break
		}
		// Stop once no evictable terminal receipt remains so protected fences stay intact.
		if !foundVictim {
			break
		}
		s.deleteReceiptLocked(victimID)
	}

	entry.expiresAt = now.Add(s.ttl)
	entry.orderElem = s.order.PushBack(entry.receipt.ExecutionID)
	s.byID[entry.receipt.ExecutionID] = entry
	// Index the idempotency key under principal + bucket/binding scope so sibling users and buckets stay strictly isolated.
	if idemKey != "" {
		s.byIdempotency[runtimeIdempotencyKey{
			principalID:      entry.principalID,
			scopeFingerprint: entry.scopeFingerprint,
			operation:        entry.receipt.Operation,
			key:              idemKey,
		}] = entry.receipt.ExecutionID
	}
	return nil, false, nil
}

// RecordCompleted stores a settled execution log entry in memory without registering an idempotency key.
func (s *RuntimeExecutionReceiptStore) RecordCompleted(_ context.Context, entry *storedRuntimeExecution) {
	// Ignore nil entries defensively.
	if s == nil || entry == nil || entry.receipt.ExecutionID == uuid.Nil {
		return
	}
	now := s.now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictExpiredLocked(now)
	// Never overwrite an already-recorded execution ID.
	if _, exists := s.byID[entry.receipt.ExecutionID]; exists {
		return
	}
	// Preserve memory bounds when adding completed ephemeral log entries.
	for len(s.byID) >= s.maxEntries && s.order.Len() > 0 {
		front := s.order.Front()
		candID, _ := front.Value.(uuid.UUID)
		rec, exists := s.byID[candID]
		// Stop before evicting protected fences.
		if exists && isProtectedRuntimeFenceStatus(rec.receipt.Status) {
			break
		}
		s.deleteReceiptLocked(candID)
	}
	entry.expiresAt = now.Add(s.ttl)
	entry.orderElem = s.order.PushBack(entry.receipt.ExecutionID)
	s.byID[entry.receipt.ExecutionID] = entry
}

// Delete removes an aborted pre-execution reservation in O(1) with zero tombstones while
// refusing to delete already-settled terminal receipts or indeterminate fences.
func (s *RuntimeExecutionReceiptStore) Delete(_ context.Context, executionID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[executionID]
	// Ignore missing records or settled terminal records so completed and indeterminate fences stay intact.
	if !ok || isTerminalRuntimeStatus(rec.receipt.Status) {
		return
	}
	s.deleteReceiptLocked(executionID)
}

// ReleaseIdempotency detaches the secondary idempotency pointer for executionID (for example after an async
// pre-dispatch quota or binding failure) while retaining the terminal failure receipt for GET inspection.
func (s *RuntimeExecutionReceiptStore) ReleaseIdempotency(_ context.Context, executionID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[executionID]
	// Ignore missing receipts, settled terminal fences, or executions that carried no Idempotency-Key.
	if !ok || isTerminalRuntimeStatus(rec.receipt.Status) || rec.receipt.IdempotencyKey == "" {
		return
	}
	lookup := runtimeIdempotencyKey{
		principalID:      rec.principalID,
		scopeFingerprint: rec.scopeFingerprint,
		operation:        rec.receipt.Operation,
		key:              rec.receipt.IdempotencyKey,
	}
	// Detach the key only if it still references this exact execution.
	if currentID, exists := s.byIdempotency[lookup]; exists && currentID == executionID {
		delete(s.byIdempotency, lookup)
	}
}

// MarkRunning transitions a queued execution receipt into the running state.
func (s *RuntimeExecutionReceiptStore) MarkRunning(_ context.Context, executionID uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Advance only queued or pending records so a settled terminal status is never overwritten.
	if rec, ok := s.byID[executionID]; ok && (rec.receipt.Status == runtimeStatusQueued || rec.receipt.Status == runtimeStatusPending) {
		rec.receipt.Status = runtimeStatusRunning
	}
}

// Complete writes the terminal state, output, lineage, and optional error onto an existing receipt and closes its done barrier.
func (s *RuntimeExecutionReceiptStore) Complete(
	_ context.Context,
	executionID uuid.UUID,
	status string,
	statusCode int,
	output json.RawMessage,
	actionRequired *RuntimeActionRequired,
	bucketID *uuid.UUID,
	authConnID *uuid.UUID,
	errDetail *RuntimeExecutionErrorDetail,
	providerLatencyMs *int,
	completedAt time.Time,
) (RuntimeExecutionReceipt, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byID[executionID]
	// Guard against updating an already-evicted, deleted, or previously settled record.
	if !ok || isTerminalRuntimeStatus(rec.receipt.Status) {
		return RuntimeExecutionReceipt{}, false
	}
	rec.receipt.Status = status
	rec.receipt.StatusCode = statusCode
	rec.receipt.Output = cloneRawJSON(output)
	rec.receipt.ActionRequired = cloneActionRequired(actionRequired)
	rec.receipt.BucketID = cloneOptionalUUID(bucketID)
	rec.receipt.AuthConnectionID = cloneOptionalUUID(authConnID)
	rec.receipt.Error = cloneErrorDetail(errDetail)
	rec.providerLatencyMs = providerLatencyMs
	rec.receipt.CompletedAt = completedAt.UTC().Format(time.RFC3339Nano)
	// Signal any bounded Prefer: wait=N waiters once the terminal state is committed.
	if rec.done != nil {
		select {
		case <-rec.done:
		default:
			close(rec.done)
		}
	}
	return cloneRuntimeReceipt(rec.receipt), true
}

// GetForPrincipal retrieves an execution receipt ONLY if principalID owns it, identity authorizes its operation,
// its resolved bucket/binding scopeFingerprint matches, and readHandleHash matches in constant time.
func (s *RuntimeExecutionReceiptStore) GetForPrincipal(
	_ context.Context,
	executionID uuid.UUID,
	identity auth.ExecutionTokenIdentity,
	readHandleHash string,
) (*storedRuntimeExecution, error) {
	now := s.now().UTC()
	s.mu.RLock()
	rec, ok := s.byID[executionID]
	// Reject missing, expired, cross-principal, or out-of-scope operations uniformly so callers cannot probe foreign IDs.
	if !ok || !now.Before(rec.expiresAt) || rec.principalID != identity.PrincipalID || !identity.AllowsOperation(rec.receipt.Operation) {
		s.mu.RUnlock()
		return nil, store.ErrExecutionRequestNotFound
	}
	// Require constant-time verification of the caller-held read handle digest.
	if readHandleHash == "" || rec.readHandleHash == "" || subtle.ConstantTimeCompare([]byte(readHandleHash), []byte(rec.readHandleHash)) != 1 {
		s.mu.RUnlock()
		return nil, store.ErrExecutionRequestNotFound
	}
	callerScope, scopeErr := computeRuntimeScopeFingerprint(identity, rec.resolvedKind, rec.resolvedServiceSlug, rec.resolvedServiceID)
	// Enforce identical bucket and binding scope so sibling substitutes or different buckets cannot read/rerun each other's receipts.
	if scopeErr != nil || subtle.ConstantTimeCompare([]byte(callerScope), []byte(rec.scopeFingerprint)) != 1 {
		s.mu.RUnlock()
		return nil, store.ErrExecutionRequestNotFound
	}
	copied := &storedRuntimeExecution{
		receipt:             cloneRuntimeReceipt(rec.receipt),
		principalID:         rec.principalID,
		scopeFingerprint:    rec.scopeFingerprint,
		readHandleHash:      rec.readHandleHash,
		resolvedKind:        rec.resolvedKind,
		resolvedVersion:     rec.resolvedVersion,
		resolvedServiceSlug: rec.resolvedServiceSlug,
		resolvedServiceID:   rec.resolvedServiceID,
		requestHash:         rec.requestHash,
		canonicalInput:      append([]byte(nil), rec.canonicalInput...),
		requestInput:        cloneAnyMap(rec.requestInput),
		requestSelector:     rec.requestSelector,
		requestPagination:   clonePaginationIntent(rec.requestPagination),
		done:                rec.done,
		expiresAt:           rec.expiresAt,
	}
	s.mu.RUnlock()
	return copied, nil
}

// Snapshot returns a thread-safe copy of one receipt by ID.
func (s *RuntimeExecutionReceiptStore) Snapshot(_ context.Context, executionID uuid.UUID) (RuntimeExecutionReceipt, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.byID[executionID]
	// Missing or already-evicted receipts return false cleanly.
	if !ok {
		return RuntimeExecutionReceipt{}, false
	}
	return cloneRuntimeReceipt(rec.receipt), true
}

// deleteReceiptLocked removes one receipt, its O(1) linked-list node, and its secondary idempotency key while holding s.mu.
func (s *RuntimeExecutionReceiptStore) deleteReceiptLocked(executionID uuid.UUID) {
	rec, ok := s.byID[executionID]
	// Ignore duplicate deletions cleanly.
	if !ok {
		return
	}
	// Unlink the eviction list element in O(1) so deleted reservations never accumulate as tombstones.
	if rec.orderElem != nil {
		s.order.Remove(rec.orderElem)
		rec.orderElem = nil
	}
	delete(s.byID, executionID)
	// Clean up the secondary idempotency index when this receipt carried an Idempotency-Key.
	if rec.receipt.IdempotencyKey != "" {
		lookup := runtimeIdempotencyKey{
			principalID:      rec.principalID,
			scopeFingerprint: rec.scopeFingerprint,
			operation:        rec.receipt.Operation,
			key:              rec.receipt.IdempotencyKey,
		}
		// Remove idempotency pointer only when it still points to this exact receipt.
		if currentID, exists := s.byIdempotency[lookup]; exists && currentID == executionID {
			delete(s.byIdempotency, lookup)
		}
	}
}

// evictExpiredLocked cleans up expired leading entries in O(expired) while holding s.mu.
func (s *RuntimeExecutionReceiptStore) evictExpiredLocked(now time.Time) {
	for front := s.order.Front(); front != nil; {
		next := front.Next()
		headID, _ := front.Value.(uuid.UUID)
		rec, exists := s.byID[headID]
		// Remove any orphaned list node defensively.
		if !exists {
			s.order.Remove(front)
			front = next
			continue
		}
		// Entries append in non-decreasing expiry order, so stop at the first live receipt.
		if now.Before(rec.expiresAt) {
			break
		}
		// Never auto-evict active or indeterminate side-effect fences on TTL expiry.
		if rec.receipt.Status == runtimeStatusQueued || rec.receipt.Status == runtimeStatusRunning || rec.receipt.Status == runtimeStatusIndeterminate {
			front = next
			continue
		}
		s.deleteReceiptLocked(headID)
		front = next
	}
}

// PostgresRuntimeReceiptStore adapts store.ExecutionRequestRepository to RuntimeReceiptStore so
// Idempotency-Key deduplication, indeterminate fences, and async receipt polling/rerun work across replicas.
type PostgresRuntimeReceiptStore struct {
	repo store.ExecutionRequestRepository
	ttl  time.Duration
	now  func() time.Time
}

// NewPostgresRuntimeReceiptStore wraps a durable ExecutionRequestRepository with bounded receipt TTL.
func NewPostgresRuntimeReceiptStore(repo store.ExecutionRequestRepository, ttl time.Duration, now func() time.Time) *PostgresRuntimeReceiptStore {
	// Return nil when no PostgreSQL execution-request repository is wired so callers can fall back explicitly.
	if repo == nil {
		return nil
	}
	// Apply the standard 24-hour receipt retention TTL when omitted or non-positive.
	if ttl <= 0 {
		ttl = defaultRuntimeReceiptTTL
	}
	// Default to wall clock when callers do not supply a deterministic clock.
	if now == nil {
		now = time.Now
	}
	return &PostgresRuntimeReceiptStore{
		repo: repo,
		ttl:  ttl,
		now:  now,
	}
}

// ReserveOrReplay persists a new execution reservation in PostgreSQL or replays a terminal
// receipt matching the caller's scoped Idempotency-Key hash.
func (s *PostgresRuntimeReceiptStore) ReserveOrReplay(
	ctx context.Context,
	entry *storedRuntimeExecution,
) (*RuntimeExecutionReceipt, bool, error) {
	// Fail closed when the backing repository or reservation entry is missing.
	if s == nil || s.repo == nil || entry == nil {
		return nil, false, store.ErrExecutionRequestInvalid
	}

	var idemHash *string
	// Store only a SHA-256 digest of Idempotency-Key so caller-chosen strings stay out of PostgreSQL indexes.
	if entry.receipt.IdempotencyKey != "" {
		sum := sha256.Sum256([]byte(entry.receipt.IdempotencyKey))
		digest := hex.EncodeToString(sum[:])
		idemHash = &digest
	}

	selectorBytes, err := marshalOptionalRuntimeSelector(entry.requestSelector)
	// Reject unserializable selector metadata before touching PostgreSQL.
	if err != nil {
		return nil, false, err
	}
	paginationBytes, err := marshalOptionalRuntimePagination(entry.requestPagination)
	// Reject unserializable pagination metadata before touching PostgreSQL.
	if err != nil {
		return nil, false, err
	}

	var serviceID *uuid.UUID
	// Persist canonical service UUID on native operations so sibling replicas can recompute scopeFingerprint.
	if entry.resolvedServiceID != uuid.Nil {
		copied := entry.resolvedServiceID
		serviceID = &copied
	}

	record := store.ExecutionRequestRecord{
		ExecutionID:        entry.receipt.ExecutionID,
		PrincipalID:        entry.principalID,
		TokenID:            entry.receipt.TokenID,
		ParentTokenID:      cloneOptionalUUID(entry.receipt.ParentTokenID),
		GrantID:            cloneOptionalUUID(entry.grantID),
		Transport:          entry.transport,
		ScopeFingerprint:   entry.scopeFingerprint,
		Operation:          entry.receipt.Operation,
		OperationKind:      string(entry.resolvedKind),
		OperationVersion:   entry.resolvedVersion,
		ServiceID:          serviceID,
		ServiceSlug:        entry.resolvedServiceSlug,
		IdempotencyKeyHash: idemHash,
		RequestHash:        entry.requestHash,
		CanonicalInput:     append([]byte(nil), entry.canonicalInput...),
		RequestSelector:    selectorBytes,
		RequestPagination:  paginationBytes,
		ReadHandleHash:     entry.readHandleHash,
		Status:             entry.receipt.Status,
		StatusCode:         entry.receipt.StatusCode,
		Attempt:            entry.receipt.Attempt,
		ExpiresAt:          s.now().UTC().Add(s.ttl),
	}

	stored, replayed, reserveErr := s.repo.ReserveOrReplay(ctx, record)
	// Surface conflict, in-progress, indeterminate, and storage errors directly to the HTTP handler.
	if reserveErr != nil {
		return nil, false, reserveErr
	}
	// On terminal replay, project the stored receipt without re-exposing plaintext read_handle.
	if replayed && stored != nil {
		projected := runtimeReceiptFromStoreRecord(*stored)
		projected.Replayed = true
		projected.IdempotencyKey = entry.receipt.IdempotencyKey
		projected.ReadHandle = ""
		return &projected, true, nil
	}
	return nil, false, nil
}

// RecordCompleted persists one already-settled execution log record to PostgreSQL using a detached
// bounded context so unkeyed synchronous native reads remain inspectable via `fused-cli logs <execution-id>`.
func (s *PostgresRuntimeReceiptStore) RecordCompleted(ctx context.Context, entry *storedRuntimeExecution) {
	// Guard against uninitialized store references or empty entries.
	if s == nil || s.repo == nil || entry == nil || entry.receipt.ExecutionID == uuid.Nil {
		return
	}
	selectorBytes, err := marshalOptionalRuntimeSelector(entry.requestSelector)
	// Drop unserializable selector metadata rather than failing the completed caller response.
	if err != nil {
		selectorBytes = nil
	}
	paginationBytes, err := marshalOptionalRuntimePagination(entry.requestPagination)
	// Drop unserializable pagination metadata rather than failing the completed caller response.
	if err != nil {
		paginationBytes = nil
	}
	var serviceID *uuid.UUID
	// Persist canonical service UUID on native operations when resolved.
	if entry.resolvedServiceID != uuid.Nil {
		copied := entry.resolvedServiceID
		serviceID = &copied
	}
	createdAt, parseCreatedErr := time.Parse(time.RFC3339Nano, entry.receipt.CreatedAt)
	// Fall back to current UTC time when CreatedAt was omitted or malformed.
	if parseCreatedErr != nil || createdAt.IsZero() {
		createdAt = s.now().UTC()
	}
	completedAt := s.now().UTC()
	// Preserve exact terminal completion timestamp when present on the receipt.
	if entry.receipt.CompletedAt != "" {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, entry.receipt.CompletedAt); parseErr == nil && !parsed.IsZero() {
			completedAt = parsed.UTC()
		}
	}
	actionBytes, _ := marshalOptionalActionRequired(entry.receipt.ActionRequired)
	record := store.ExecutionRequestRecord{
		ExecutionID:       entry.receipt.ExecutionID,
		PrincipalID:       entry.principalID,
		TokenID:           entry.receipt.TokenID,
		ParentTokenID:     cloneOptionalUUID(entry.receipt.ParentTokenID),
		GrantID:           cloneOptionalUUID(entry.grantID),
		Transport:         entry.transport,
		ScopeFingerprint:  entry.scopeFingerprint,
		Operation:         entry.receipt.Operation,
		OperationKind:     string(entry.resolvedKind),
		OperationVersion:  entry.resolvedVersion,
		ServiceID:         serviceID,
		ServiceSlug:       entry.resolvedServiceSlug,
		RequestHash:       entry.requestHash,
		CanonicalInput:    append([]byte(nil), entry.canonicalInput...),
		RequestSelector:   selectorBytes,
		RequestPagination: paginationBytes,
		ReadHandleHash:    entry.readHandleHash,
		Status:            entry.receipt.Status,
		StatusCode:        entry.receipt.StatusCode,
		OutputJSON:        cloneRawJSON(entry.receipt.Output),
		ActionRequired:    actionBytes,
		BucketID:          cloneOptionalUUID(entry.receipt.BucketID),
		AuthConnectionID:  cloneOptionalUUID(entry.receipt.AuthConnectionID),
		Attempt:           entry.receipt.Attempt,
		ProviderLatencyMs: entry.providerLatencyMs,
		CreatedAt:         createdAt.UTC(),
		UpdatedAt:         completedAt,
		CompletedAt:       &completedAt,
		ExpiresAt:         completedAt.Add(s.ttl),
	}
	// Persist classified error metadata without storing provider secrets.
	if entry.receipt.Error != nil {
		record.ErrorCode = entry.receipt.Error.Code
		record.ErrorMessage = entry.receipt.Error.Message
		// Copy explicit retryable flag when present on the error detail.
		if entry.receipt.Error.Retryable != nil {
			record.ErrorRetryable = *entry.receipt.Error.Retryable
		}
	}
	writeCtx, cancel := detachedReceiptWriteContext(ctx)
	defer cancel()
	// Log only a sanitized error code if post-execution audit logging fails; never fail the caller response.
	if err := s.repo.RecordCompleted(writeCtx, record); err != nil {
		slog.WarnContext(writeCtx, "Failed to record completed execution log", slog.String("error_code", "execution_log_record_failed"))
	}
}

// Delete cleans up a pre-dispatch reservation from PostgreSQL using a detached bounded context
// so cancelled requests still release their reservation while protecting settled terminal fences.
func (s *PostgresRuntimeReceiptStore) Delete(ctx context.Context, executionID uuid.UUID) {
	// Guard against uninitialized store references.
	if s == nil || s.repo == nil {
		return
	}
	writeCtx, cancel := detachedReceiptWriteContext(ctx)
	defer cancel()
	// Log only a sanitized error code if pre-dispatch cleanup fails.
	if err := s.repo.Delete(writeCtx, executionID); err != nil {
		slog.WarnContext(writeCtx, "Failed to delete pre-dispatch execution request", slog.String("error_code", "execution_request_delete_failed"))
	}
}

// ReleaseIdempotency detaches idempotency_key_hash in PostgreSQL using a detached bounded context
// after a pre-dispatch async rejection so expired/cancelled runs do not leave keys permanently locked.
func (s *PostgresRuntimeReceiptStore) ReleaseIdempotency(ctx context.Context, executionID uuid.UUID) {
	// Guard against uninitialized store references.
	if s == nil || s.repo == nil {
		return
	}
	writeCtx, cancel := detachedReceiptWriteContext(ctx)
	defer cancel()
	// Log only a sanitized error code if pre-dispatch idempotency detachment fails.
	if err := s.repo.ReleaseIdempotency(writeCtx, executionID); err != nil {
		slog.WarnContext(writeCtx, "Failed to release execution request idempotency key", slog.String("error_code", "execution_request_release_failed"))
	}
}

// MarkRunning promotes a queued async execution request into the running state in PostgreSQL.
func (s *PostgresRuntimeReceiptStore) MarkRunning(ctx context.Context, executionID uuid.UUID) {
	// Guard against uninitialized store references.
	if s == nil || s.repo == nil {
		return
	}
	// Log only a sanitized error code if transitioning queued -> running fails.
	if err := s.repo.MarkRunning(ctx, executionID); err != nil {
		slog.WarnContext(ctx, "Failed to mark execution request running", slog.String("error_code", "execution_request_mark_running_failed"))
	}
}

// Complete commits the terminal execution receipt state to PostgreSQL atomically using a detached
// bounded context so cancelled or timed-out executions always persist indeterminate/failed states.
func (s *PostgresRuntimeReceiptStore) Complete(
	ctx context.Context,
	executionID uuid.UUID,
	status string,
	statusCode int,
	output json.RawMessage,
	actionRequired *RuntimeActionRequired,
	bucketID *uuid.UUID,
	authConnID *uuid.UUID,
	errDetail *RuntimeExecutionErrorDetail,
	providerLatencyMs *int,
	completedAt time.Time,
) (RuntimeExecutionReceipt, bool) {
	// Guard against uninitialized store references.
	if s == nil || s.repo == nil {
		return RuntimeExecutionReceipt{}, false
	}
	actionBytes, _ := marshalOptionalActionRequired(actionRequired)
	terminal := store.ExecutionRequestTerminalState{
		Status:            status,
		StatusCode:        statusCode,
		OutputJSON:        cloneRawJSON(output),
		ActionRequired:    actionBytes,
		BucketID:          cloneOptionalUUID(bucketID),
		AuthConnectionID:  cloneOptionalUUID(authConnID),
		ProviderLatencyMs: providerLatencyMs,
		CompletedAt:       completedAt.UTC(),
	}
	// Project optional error details without persisting any provider secrets.
	if errDetail != nil {
		terminal.ErrorCode = errDetail.Code
		terminal.ErrorMessage = errDetail.Message
		// Copy explicit retryable boolean when supplied on the classified failure.
		if errDetail.Retryable != nil {
			terminal.ErrorRetryable = *errDetail.Retryable
		}
	}
	writeCtx, cancel := detachedReceiptWriteContext(ctx)
	defer cancel()
	updated, err := s.repo.Complete(writeCtx, executionID, terminal)
	// Log sanitized diagnostics on storage errors without masking the caller response.
	if err != nil || updated == nil {
		slog.WarnContext(writeCtx, "Failed to persist terminal execution request", slog.String("error_code", "execution_request_complete_failed"))
		return RuntimeExecutionReceipt{}, false
	}
	return runtimeReceiptFromStoreRecord(*updated), true
}

// detachedReceiptWriteContext derives a bounded persistence context detached from request cancellation
// so terminal status commits and pre-dispatch cleanups always reach PostgreSQL.
func detachedReceiptWriteContext(ctx context.Context) (context.Context, context.CancelFunc) {
	// Fall back to context.Background when callers pass a nil context defensively.
	if ctx == nil {
		return context.WithTimeout(context.Background(), defaultReceiptWriteTimeout)
	}
	return context.WithTimeout(context.WithoutCancel(ctx), defaultReceiptWriteTimeout)
}

// GetForPrincipal loads one unexpired execution receipt from PostgreSQL and enforces exact
// principal ownership, operation allowlist, constant-time read-handle digest, and bucket/binding scope,
// preserving transient storage errors separately from store.ErrExecutionRequestNotFound.
func (s *PostgresRuntimeReceiptStore) GetForPrincipal(
	ctx context.Context,
	executionID uuid.UUID,
	identity auth.ExecutionTokenIdentity,
	readHandleHash string,
) (*storedRuntimeExecution, error) {
	// Fail closed with a storage availability error when the repository is uninitialized.
	if s == nil || s.repo == nil {
		return nil, errors.New("execution request store is unavailable")
	}
	rec, err := s.repo.GetByIDForPrincipal(ctx, executionID, identity.PrincipalID, readHandleHash)
	// Preserve transient database errors so HTTP handlers return 503 instead of a deceptive 404.
	if err != nil {
		if errors.Is(err, store.ErrExecutionRequestNotFound) {
			return nil, store.ErrExecutionRequestNotFound
		}
		return nil, err
	}
	// Treat unexpected nil records as absent receipts.
	if rec == nil {
		return nil, store.ErrExecutionRequestNotFound
	}
	// Enforce narrowed substitute operation allowlists even when PrincipalID and read handle match.
	if !identity.AllowsOperation(rec.Operation) {
		return nil, store.ErrExecutionRequestNotFound
	}
	serviceID := uuid.Nil
	// Unpack optional service UUID for native scope fingerprint recomputation.
	if rec.ServiceID != nil {
		serviceID = *rec.ServiceID
	}
	serviceSlug := rec.ServiceSlug
	// Recover base service slug from canonical "<service>[/<surface>]:<op>" when omitted on service rows.
	if serviceSlug == "" && rec.OperationKind == store.ExecutionRequestKindService {
		// Strip any /mcp or /a2a surface suffix so scope fingerprints match the owning workspace service.
		if baseSlug, ok := auth.BaseTargetFromOperation(rec.Operation); ok {
			serviceSlug = baseSlug
		} else {
			serviceSlug, _, _ = strings.Cut(rec.Operation, ":")
		}
	}
	callerScope, scopeErr := computeRuntimeScopeFingerprint(identity, sandbox.FlatCatalogKind(rec.OperationKind), serviceSlug, serviceID)
	// Enforce exact bucket and fixed-binding scope equality in constant time across replicas.
	if scopeErr != nil || subtle.ConstantTimeCompare([]byte(callerScope), []byte(rec.ScopeFingerprint)) != 1 {
		return nil, store.ErrExecutionRequestNotFound
	}

	reqInput, canonicalInput, inputErr := parseRuntimeInputObject(rec.CanonicalInput)
	// Fail closed on corrupted persisted canonical_input instead of silently substituting `{}` for reruns.
	if inputErr != nil {
		slog.WarnContext(ctx, "Persisted execution request canonical_input is invalid", slog.String("error_code", "execution_request_corrupt_input"))
		return nil, errors.New("persisted execution request canonical_input is invalid")
	}
	var reqSelector sandbox.TokenExecutionSelector
	// Decode stored optional selector metadata for lossless cross-replica reruns.
	if len(rec.RequestSelector) > 0 {
		// Fail closed if persisted selector JSONB is corrupted.
		if err := json.Unmarshal(rec.RequestSelector, &reqSelector); err != nil {
			return nil, errors.New("persisted execution request selector is invalid")
		}
	}
	var reqPagination *engine.PaginationIntent
	// Decode stored optional pagination intent for lossless cross-replica reruns.
	if len(rec.RequestPagination) > 0 {
		var parsed engine.PaginationIntent
		// Fail closed if persisted pagination JSONB is corrupted.
		if err := json.Unmarshal(rec.RequestPagination, &parsed); err != nil {
			return nil, errors.New("persisted execution request pagination is invalid")
		}
		reqPagination = &parsed
	}

	return &storedRuntimeExecution{
		receipt:             runtimeReceiptFromStoreRecord(*rec),
		principalID:         rec.PrincipalID,
		scopeFingerprint:    rec.ScopeFingerprint,
		readHandleHash:      rec.ReadHandleHash,
		resolvedKind:        sandbox.FlatCatalogKind(rec.OperationKind),
		resolvedVersion:     rec.OperationVersion,
		resolvedServiceSlug: serviceSlug,
		resolvedServiceID:   serviceID,
		requestHash:         rec.RequestHash,
		canonicalInput:      canonicalInput,
		requestInput:        reqInput,
		requestSelector:     reqSelector,
		requestPagination:   reqPagination,
		expiresAt:           rec.ExpiresAt,
	}, nil
}

// Snapshot loads the latest receipt snapshot by executionID from PostgreSQL for post-wait async responses.
func (s *PostgresRuntimeReceiptStore) Snapshot(ctx context.Context, executionID uuid.UUID) (RuntimeExecutionReceipt, bool) {
	// Guard against uninitialized store references.
	if s == nil || s.repo == nil {
		return RuntimeExecutionReceipt{}, false
	}
	rec, err := s.repo.Snapshot(ctx, executionID)
	// Missing receipts return false cleanly.
	if err != nil || rec == nil {
		return RuntimeExecutionReceipt{}, false
	}
	return runtimeReceiptFromStoreRecord(*rec), true
}

// runtimeReceiptFromStoreRecord projects one durable store.ExecutionRequestRecord into the wire receipt DTO.
func runtimeReceiptFromStoreRecord(rec store.ExecutionRequestRecord) RuntimeExecutionReceipt {
	receipt := RuntimeExecutionReceipt{
		ExecutionID:      rec.ExecutionID,
		Operation:        rec.Operation,
		Kind:             rec.OperationKind,
		Status:           rec.Status,
		StatusCode:       rec.StatusCode,
		Output:           cloneRawJSON(rec.OutputJSON),
		ActionRequired:   unmarshalOptionalActionRequired(rec.ActionRequired),
		BucketID:         cloneOptionalUUID(rec.BucketID),
		TokenID:          rec.TokenID,
		ParentTokenID:    cloneOptionalUUID(rec.ParentTokenID),
		AuthConnectionID: cloneOptionalUUID(rec.AuthConnectionID),
		Attempt:          rec.Attempt,
		CreatedAt:        rec.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
	// Populate completion timestamp only once the execution reached a terminal state.
	if rec.CompletedAt != nil && !rec.CompletedAt.IsZero() {
		receipt.CompletedAt = rec.CompletedAt.UTC().Format(time.RFC3339Nano)
	}
	// Project structured error detail whenever an error code or message was persisted.
	if rec.ErrorCode != "" || rec.ErrorMessage != "" {
		retryable := rec.ErrorRetryable
		receipt.Error = &RuntimeExecutionErrorDetail{
			Code:      rec.ErrorCode,
			Message:   rec.ErrorMessage,
			Retryable: &retryable,
		}
	}
	return receipt
}

// marshalOptionalRuntimeSelector encodes a non-empty selector to JSON bytes for JSONB persistence.
func marshalOptionalRuntimeSelector(sel sandbox.TokenExecutionSelector) ([]byte, error) {
	// Omit selector JSONB when all selector fields are empty.
	if sel == (sandbox.TokenExecutionSelector{}) {
		return nil, nil
	}
	return json.Marshal(sel)
}

// marshalOptionalRuntimePagination encodes optional pagination controls to JSON bytes for JSONB persistence.
func marshalOptionalRuntimePagination(p *engine.PaginationIntent) ([]byte, error) {
	// Omit pagination JSONB when callers did not specify pagination intent.
	if p == nil {
		return nil, nil
	}
	return json.Marshal(p)
}

// TokenRuntimeHandler owns the single workspace runtime HTTP endpoints (/v1/execute, /v1/catalog, /v1/executions/*)
// and tracks in-flight Prefer: respond-async goroutines so Engine shutdown commits indeterminate receipts before DB close.
type TokenRuntimeHandler struct {
	validator   auth.ExecutionTokenValidator
	executor    *sandbox.TokenRuntimeExecutor
	receipts    RuntimeReceiptStore
	connect     *RuntimeConnectService
	now         func() time.Time
	shutdownCtx context.Context
	shutdownFn  context.CancelFunc
	stopOnce    sync.Once
	asyncMu     sync.Mutex
	stopping    bool
	asyncWG     sync.WaitGroup
}

// NewTokenRuntimeHandler constructs a TokenRuntimeHandler with bounded receipt defaults and graceful async drain.
func NewTokenRuntimeHandler(deps TokenRuntimeHandlerDeps) *TokenRuntimeHandler {
	nowFn := deps.Now
	// Default to wall clock when callers omit a custom clock.
	if nowFn == nil {
		nowFn = time.Now
	}
	receipts := deps.Receipts
	// Allocate a bounded in-memory receipt store when callers do not supply a shared instance.
	if receipts == nil {
		receipts = NewRuntimeExecutionReceiptStore(defaultRuntimeReceiptCap, defaultRuntimeReceiptTTL, nowFn)
	}
	shutdownCtx, shutdownFn := context.WithCancel(context.Background())
	return &TokenRuntimeHandler{
		validator:   deps.Validator,
		executor:    deps.Executor,
		receipts:    receipts,
		connect:     deps.Connect,
		now:         nowFn,
		shutdownCtx: shutdownCtx,
		shutdownFn:  shutdownFn,
	}
}

// MountRoutes registers POST /v1/execute, GET /v1/catalog, GET /v1/executions/{execution_id},
// and POST /v1/executions/{execution_id}/rerun on r.
func (h *TokenRuntimeHandler) MountRoutes(r chi.Router) {
	// Refuse mounting when either handler or router is nil.
	if h == nil || r == nil {
		return
	}
	r.Post("/v1/execute", h.handleExecute)
	r.Get("/v1/catalog", h.handleCatalog)
	r.Get("/v1/executions/{execution_id}", h.handleGetExecution)
	r.Post("/v1/executions/{execution_id}/rerun", h.handleRerunExecution)
}

// Stop stops admitting new Prefer: respond-async runs, cancels active async executions so they commit
// durable indeterminate receipts via detached write contexts, and waits until all in-flight runs settle or ctx expires.
func (h *TokenRuntimeHandler) Stop(ctx context.Context) error {
	// Allow nil handlers to stop cleanly during optional Engine teardown.
	if h == nil {
		return nil
	}
	h.stopOnce.Do(func() {
		h.asyncMu.Lock()
		h.stopping = true
		h.asyncMu.Unlock()
		h.shutdownFn()
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.asyncWG.Wait()
	}()
	// Bound drain wait to the caller's shutdown context so process exit cannot hang indefinitely.
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// MountTokenRuntimeRoutes mounts POST /v1/execute, GET /v1/catalog, GET /v1/executions/{execution_id},
// and POST /v1/executions/{execution_id}/rerun authenticated strictly by workspace Execution Tokens.
func MountTokenRuntimeRoutes(r chi.Router, deps TokenRuntimeHandlerDeps) {
	// Refuse mounting when router is nil.
	if r == nil {
		return
	}
	NewTokenRuntimeHandler(deps).MountRoutes(r)
}

// handleExecute authenticates a Bearer Execution Token, enforces runtime transport + operation allowlist +
// shared parent+child quota, deduplicates Idempotency-Key per principal, and dispatches native or app execution.
func (h *TokenRuntimeHandler) handleExecute(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.execute")
	defer span.End()

	identity, ok := h.authenticateRuntimeRequest(ctx, w, r, true)
	// Stop immediately on missing, invalid, expired, or transport-forbidden execution tokens.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	// Fail closed when the runtime executor is unavailable.
	if h.executor == nil {
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution runtime is unavailable.", true)
		return
	}

	var payload RuntimeExecuteRequest
	// Strictly decode one bounded JSON request document without unknown fields.
	if err := decodeOneStrictJSON(http.MaxBytesReader(w, r.Body, maxRuntimeExecuteBodyBytes), &payload); err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execute_request", "The execution request body is invalid.", false)
		return
	}

	input, canonicalInput, err := parseRuntimeInputObject(payload.Input)
	// Reject non-object input payloads before checking quotas or contacting providers.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execute_request", "Execution input must be a valid JSON object.", false)
		return
	}

	idempotencyKey, err := parseRuntimeIdempotencyHeader(r)
	// Reject malformed or header-unsafe Idempotency-Key values.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_idempotency_key", "The Idempotency-Key header is invalid.", false)
		return
	}

	prefer, err := parseRuntimePreferHeader(r)
	// Reject malformed Prefer wait bounds outside 0..30 seconds.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_prefer_header", "The Prefer header is invalid.", false)
		return
	}

	var pagination *engine.PaginationIntent
	// Validate optional pagination ceiling before resolution.
	if payload.Pagination != nil {
		// Reject zero or negative max_pages before loading service contracts.
		if payload.Pagination.MaxPages < 1 {
			writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execute_request", "pagination.max_pages must be a positive integer.", false)
			return
		}
		pagination = &engine.PaginationIntent{MaxPages: payload.Pagination.MaxPages}
	}

	var rawSelector sandbox.TokenExecutionSelector
	// Copy optional caller selector before binding-mode validation and sanitization.
	if payload.Selector != nil {
		rawSelector = *payload.Selector
	}
	selector, err := sandbox.ValidateAndSanitizeTokenSelectorForIdentity(identity, rawSelector)
	// Validate binding mode, verified-actor isolation, and caller selector uniformly before computing hashes or touching catalog storage.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}

	// Enforce operation allowlist and flat-catalog resolution once before allocating receipts or consuming quota.
	resolved, err := h.executor.Resolve(ctx, identity, payload.Operation)
	// Map authorization, syntax, version-pin, and missing-operation errors to exact HTTP codes.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}
	// Reject missing Idempotency-Key when the operation declares idempotency="required".
	if resolved.Idempotency == "required" && idempotencyKey == "" {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "idempotency_key_required", "This operation requires an Idempotency-Key header.", false)
		return
	}

	scopeFingerprint, err := computeRuntimeScopeFingerprint(identity, resolved.Kind, resolved.ServiceSlug, resolved.ServiceID)
	// Fail closed on conflicting service bucket bindings or invalid binding modes before touching receipts.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}

	requestHash := computeRuntimeRequestHash(resolved.Operation, resolved.Version, canonicalInput, selector, pagination)
	h.executeWithReceipt(ctx, w, r, span, identity, resolved, scopeFingerprint, canonicalInput, input, selector, pagination, idempotencyKey, requestHash, 1, prefer)
}

// handleCatalog authenticates strictly via Bearer Execution Token and returns the token-filtered CatalogResponse.
func (h *TokenRuntimeHandler) handleCatalog(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.catalog")
	defer span.End()

	identity, ok := h.authenticateRuntimeRequest(ctx, w, r, false)
	// Reject missing, invalid, or revoked execution tokens without control-plane key fallback.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	// Fail closed when the runtime executor/catalog resolver is unavailable.
	if h.executor == nil {
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "catalog_unavailable", "Runtime catalog is unavailable.", true)
		return
	}

	selector, selErr := sandbox.ExtractHeaderTokenSelector(r.Header, identity)
	// Reject malformed, duplicate, verified-actor-conflicting, or control-character X-Fused-* selector headers fail-closed.
	if selErr != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_selector", selErr.Error(), false)
		return
	}

	catalog, err := h.executor.CatalogWithSelector(ctx, identity, selector)
	// Return 503 without leaking store diagnostics when catalog projection fails.
	if err != nil {
		span.SetStatus(codes.Error, "catalog_failed")
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "catalog_unavailable", "Runtime catalog could not be loaded.", true)
		return
	}
	writeRESTExecutionJSON(w, http.StatusOK, catalog)
}

// handleGetExecution retrieves one execution receipt strictly owned by the presenting token's PrincipalID,
// matching bucket/binding scope, and constant-time X-Execution-Read-Handle credential.
func (h *TokenRuntimeHandler) handleGetExecution(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.executions.get")
	defer span.End()

	identity, ok := h.authenticateRuntimeRequest(ctx, w, r, true)
	// Require an active Bearer Execution Token authorized for the runtime transport.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	executionID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "execution_id")))
	// Reject malformed execution IDs before checking receipt storage.
	if err != nil || executionID == uuid.Nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execution_id", "The execution_id path parameter must be a valid UUID.", false)
		return
	}

	readHandleHash, present, handleErr := parseRuntimeReadHandleHeader(r)
	// Reject duplicate or malformed X-Execution-Read-Handle headers cleanly with HTTP 400.
	if handleErr != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_read_handle", "The X-Execution-Read-Handle header is invalid.", false)
		return
	}
	// Missing read handles return uniform 404 to prevent execution ID existence probing.
	if !present {
		writeRuntimeExecuteError(w, http.StatusNotFound, "execution_not_found", "The requested execution was not found.", false)
		return
	}

	stored, getErr := h.receipts.GetForPrincipal(ctx, executionID, identity, readHandleHash)
	// Return uniform 404 for absent/unauthorized receipts and retryable 503 for transient storage outages.
	if getErr != nil {
		// Collapse missing, expired, foreign-principal, scope-mismatched, and handle-mismatched receipts into 404.
		if errors.Is(getErr, store.ErrExecutionRequestNotFound) {
			writeRuntimeExecuteError(w, http.StatusNotFound, "execution_not_found", "The requested execution was not found.", false)
			return
		}
		span.SetStatus(codes.Error, "receipt_lookup_failed")
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution state storage is unavailable.", true)
		return
	}
	writeRESTExecutionJSON(w, http.StatusOK, stored.receipt)
}

// handleRerunExecution replays an existing terminal execution strictly owned by the presenting token's PrincipalID,
// matching bucket/binding scope, and constant-time X-Execution-Read-Handle credential.
func (h *TokenRuntimeHandler) handleRerunExecution(w http.ResponseWriter, r *http.Request) {
	ctx, span := otel.Tracer("engine").Start(r.Context(), "engine.api.runtime.executions.rerun")
	defer span.End()

	identity, ok := h.authenticateRuntimeRequest(ctx, w, r, true)
	// Require an active Bearer Execution Token authorized for the runtime transport.
	if !ok {
		return
	}
	recordRuntimeTokenSpanAttrs(span, identity)

	// Fail closed when the runtime executor is unavailable.
	if h.executor == nil {
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution runtime is unavailable.", true)
		return
	}

	executionID, err := uuid.Parse(strings.TrimSpace(chi.URLParam(r, "execution_id")))
	// Reject malformed execution IDs before reading stored execution metadata.
	if err != nil || executionID == uuid.Nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execution_id", "The execution_id path parameter must be a valid UUID.", false)
		return
	}

	// Validate optional rerun body so oversized, malformed, or unexpected override fields fail closed.
	if err := validateOptionalRerunBody(w, r); err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_rerun_request", "The rerun request body must be empty or an empty JSON object.", false)
		return
	}

	idempotencyKey, err := parseRuntimeIdempotencyHeader(r)
	// Reject invalid Idempotency-Key headers on rerun requests.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_idempotency_key", "The Idempotency-Key header is invalid.", false)
		return
	}
	prefer, err := parseRuntimePreferHeader(r)
	// Reject invalid Prefer headers on rerun requests.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_prefer_header", "The Prefer header is invalid.", false)
		return
	}

	readHandleHash, present, handleErr := parseRuntimeReadHandleHeader(r)
	// Reject duplicate or malformed X-Execution-Read-Handle headers cleanly with HTTP 400.
	if handleErr != nil {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_read_handle", "The X-Execution-Read-Handle header is invalid.", false)
		return
	}
	// Missing read handles return uniform 404 to prevent execution ID probing.
	if !present {
		writeRuntimeExecuteError(w, http.StatusNotFound, "execution_not_found", "The requested execution was not found.", false)
		return
	}

	source, getErr := h.receipts.GetForPrincipal(ctx, executionID, identity, readHandleHash)
	// Return uniform 404 for unauthorized/missing receipts and retryable 503 for transient storage outages.
	if getErr != nil {
		// Collapse missing, expired, foreign-principal, scope-mismatched, and handle-mismatched receipts into 404.
		if errors.Is(getErr, store.ErrExecutionRequestNotFound) {
			writeRuntimeExecuteError(w, http.StatusNotFound, "execution_not_found", "The requested execution was not found.", false)
			return
		}
		span.SetStatus(codes.Error, "receipt_lookup_failed")
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution state storage is unavailable.", true)
		return
	}
	// Refuse rerunning an execution that has not yet reached a terminal state.
	if !isTerminalRuntimeStatus(source.receipt.Status) {
		writeRuntimeExecuteError(w, http.StatusConflict, "execution_in_progress", "Cannot rerun an execution that is still in progress.", true)
		return
	}

	// Re-resolve the operation under the current presenting token identity and version pins.
	resolved, err := h.executor.Resolve(ctx, identity, source.receipt.Operation)
	// Reject reruns if the target version was disabled or token grants narrowed since the original run.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}
	// Enforce idempotency="required" consistently on reruns just like initial POST /v1/execute calls.
	if resolved.Idempotency == "required" && idempotencyKey == "" {
		writeRuntimeExecuteError(w, http.StatusBadRequest, "idempotency_key_required", "This operation requires an Idempotency-Key header.", false)
		return
	}

	sanitizedSelector, err := sandbox.ValidateAndSanitizeTokenSelectorForIdentity(identity, source.requestSelector)
	// Re-validate stored selector against the presenting token's current binding mode and verified-actor isolation.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}
	scopeFingerprint, err := computeRuntimeScopeFingerprint(identity, resolved.Kind, resolved.ServiceSlug, resolved.ServiceID)
	// Recompute bucket and binding scope fingerprint fail-closed for the rerun receipt.
	if err != nil {
		writeRuntimeAdmissionError(w, span, err)
		return
	}

	nextAttempt := source.receipt.Attempt + 1
	// Guard against zero-initialized historical attempt counts.
	if nextAttempt < 2 {
		nextAttempt = 2
	}
	canonicalInput := source.canonicalInput
	// Default missing canonical input bytes defensively to canonical empty JSON object.
	if len(canonicalInput) == 0 {
		canonicalInput = []byte("{}")
	}
	requestHash := computeRuntimeRequestHash(resolved.Operation, resolved.Version, canonicalInput, sanitizedSelector, source.requestPagination)
	h.executeWithReceipt(ctx, w, r, span, identity, resolved, scopeFingerprint, canonicalInput, source.requestInput, sanitizedSelector, source.requestPagination, idempotencyKey, requestHash, nextAttempt, prefer)
}

// executeWithReceipt handles unkeyed native read fast-paths, idempotency replay, read_handle minting,
// synchronous execution, and Prefer: respond-async / wait=N lifecycle without repeating flat-catalog resolution.
func (h *TokenRuntimeHandler) executeWithReceipt(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	span interface {
		SetAttributes(...attribute.KeyValue)
		SetStatus(codes.Code, string)
	},
	identity auth.ExecutionTokenIdentity,
	resolved sandbox.ResolvedFlatOperation,
	scopeFingerprint string,
	canonicalInput []byte,
	input map[string]any,
	selector sandbox.TokenExecutionSelector,
	pagination *engine.PaginationIntent,
	idempotencyKey string,
	requestHash string,
	attempt int,
	prefer runtimePreferOptions,
) {
	// Bypass durable receipt storage strictly on fresh (attempt == 1) unkeyed synchronous native reads
	// (idempotency == "off") so single-step native reads avoid Postgres reservation overhead while all
	// keyed calls, async calls, mutating calls, reruns, and Capability App calls remain durably backed.
	if attempt == 1 &&
		resolved.Kind == sandbox.FlatCatalogKindService &&
		resolved.Idempotency == "off" &&
		idempotencyKey == "" &&
		!prefer.respondAsync {
		h.executeEphemeralSyncNative(ctx, w, span, identity, resolved, scopeFingerprint, canonicalInput, requestHash, input, selector, pagination, attempt)
		return
	}

	now := h.now().UTC()
	executionID := uuid.New()
	readHandle, readHandleHash, handleErr := mintRuntimeReadHandle()
	// Fail closed if OS cryptographic randomness is unavailable for minting execution read handles.
	if handleErr != nil {
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution runtime is unavailable.", true)
		return
	}

	initialStatus := runtimeStatusRunning
	// Asynchronous executions enter queued state until their background worker begins dispatch.
	if prefer.respondAsync {
		initialStatus = runtimeStatusQueued
	}
	entry := &storedRuntimeExecution{
		receipt: RuntimeExecutionReceipt{
			ExecutionID:    executionID,
			Operation:      resolved.Operation,
			Kind:           string(resolved.Kind),
			Status:         initialStatus,
			TokenID:        identity.TokenID,
			ParentTokenID:  cloneOptionalUUID(identity.ParentTokenID),
			IdempotencyKey: idempotencyKey,
			Attempt:        attempt,
			CreatedAt:      now.Format(time.RFC3339Nano),
		},
		principalID:         identity.PrincipalID,
		grantID:             cloneOptionalUUID(identity.GrantID),
		transport:           string(auth.ExecutionTransportRuntime),
		scopeFingerprint:    scopeFingerprint,
		readHandleHash:      readHandleHash,
		resolvedKind:        resolved.Kind,
		resolvedVersion:     resolved.Version,
		resolvedServiceSlug: resolved.ServiceSlug,
		resolvedServiceID:   resolved.ServiceID,
		requestHash:         requestHash,
		canonicalInput:      append([]byte(nil), canonicalInput...),
		requestInput:        cloneAnyMap(input),
		requestSelector:     selector,
		requestPagination:   clonePaginationIntent(pagination),
		done:                make(chan struct{}),
	}

	replayedReceipt, replayed, reserveErr := h.receipts.ReserveOrReplay(ctx, entry)
	// Map idempotency payload conflicts, in-progress races, indeterminate fences, and storage outages fail-closed.
	if reserveErr != nil {
		switch {
		case errors.Is(reserveErr, errRuntimeIdempotencyConflict):
			writeRuntimeExecuteError(w, http.StatusConflict, "idempotency_key_conflict", "Idempotency-Key was already used with a different request payload.", false)
		case errors.Is(reserveErr, errRuntimeExecutionInProgress):
			writeRuntimeExecuteError(w, http.StatusConflict, "execution_in_progress", "An execution with this Idempotency-Key is already in progress.", true)
		case errors.Is(reserveErr, errRuntimeExecutionIndeterminate):
			writeRuntimeExecuteError(w, http.StatusConflict, "execution_indeterminate", "The previous execution with this Idempotency-Key ended in an indeterminate state.", false)
		default:
			span.SetStatus(codes.Error, "receipt_reservation_failed")
			writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution state storage is unavailable.", true)
		}
		return
	}
	// Return replayed receipts immediately without re-executing upstream operations or burning quota.
	if replayed && replayedReceipt != nil {
		statusCode := http.StatusOK
		// Non-terminal replayed executions still return 202 Accepted so callers continue polling.
		if !isTerminalRuntimeStatus(replayedReceipt.Status) {
			statusCode = http.StatusAccepted
		}
		writeRESTExecutionJSON(w, statusCode, replayedReceipt)
		return
	}

	execReq := sandbox.TokenExecuteRequest{
		Identity:       identity,
		Operation:      resolved.Operation,
		Input:          input,
		Selector:       selector,
		Pagination:     pagination,
		IdempotencyKey: idempotencyKey,
		ExecutionID:    executionID,
		Transport:      auth.ExecutionTransportRuntime,
	}

	// Execute asynchronously when caller sets Prefer: respond-async, optionally waiting up to wait=N seconds.
	if prefer.respondAsync {
		h.runExecutionAsync(ctx, w, r, entry.receipt, readHandle, resolved, execReq, prefer.waitSeconds)
		return
	}

	res, execErr := h.executor.ExecuteResolved(ctx, resolved, execReq)
	// Admission errors occur before any upstream side effects; release the idempotency slot so retries work cleanly.
	if isRuntimePreDispatchError(execErr) {
		h.receipts.Delete(ctx, executionID)
		writeRuntimeAdmissionError(w, span, execErr)
		return
	}

	receipt := h.finalizeReceipt(ctx, entry.receipt, resolved.ServiceSlug, selector, res, execErr)
	// Echo caller-supplied Idempotency-Key on the creation response without storing plaintext keys in PostgreSQL.
	if receipt.IdempotencyKey == "" {
		receipt.IdempotencyKey = idempotencyKey
	}
	// Return the one-time plaintext read_handle only on the creation response (store keeps SHA-256 digest only).
	receipt.ReadHandle = readHandle
	span.SetAttributes(
		attribute.String("execution.id", receipt.ExecutionID.String()),
		attribute.String("execution.status", receipt.Status),
	)
	// Mark OTEL span status on logical execution failure without leaking provider payloads.
	if receipt.Error != nil {
		span.SetStatus(codes.Error, receipt.Error.Code)
	}
	writeRESTExecutionJSON(w, http.StatusOK, receipt)
}

// executeEphemeralSyncNative dispatches an unkeyed synchronous native read directly in Go without
// pre-dispatch reservation overhead, persists a completed execution log row for operator lookup,
// and returns a fresh receipt envelope on completion.
func (h *TokenRuntimeHandler) executeEphemeralSyncNative(
	ctx context.Context,
	w http.ResponseWriter,
	span interface {
		SetAttributes(...attribute.KeyValue)
		SetStatus(codes.Code, string)
	},
	identity auth.ExecutionTokenIdentity,
	resolved sandbox.ResolvedFlatOperation,
	scopeFingerprint string,
	canonicalInput []byte,
	requestHash string,
	input map[string]any,
	selector sandbox.TokenExecutionSelector,
	pagination *engine.PaginationIntent,
	attempt int,
) {
	createdAt := h.now().UTC()
	executionID := uuid.New()
	execReq := sandbox.TokenExecuteRequest{
		Identity:    identity,
		Operation:   resolved.Operation,
		Input:       input,
		Selector:    selector,
		Pagination:  pagination,
		ExecutionID: executionID,
		Transport:   auth.ExecutionTransportRuntime,
	}

	res, execErr := h.executor.ExecuteResolved(ctx, resolved, execReq)
	// Admission failures map identically to durable requests without touching storage.
	if isRuntimePreDispatchError(execErr) {
		writeRuntimeAdmissionError(w, span, execErr)
		return
	}

	base := RuntimeExecutionReceipt{
		ExecutionID:   executionID,
		Operation:     resolved.Operation,
		Kind:          string(resolved.Kind),
		TokenID:       identity.TokenID,
		ParentTokenID: cloneOptionalUUID(identity.ParentTokenID),
		Attempt:       attempt,
		CreatedAt:     createdAt.Format(time.RFC3339Nano),
	}
	receipt := h.buildReceiptWithInBandConnect(ctx, base, resolved.ServiceSlug, selector, res, execErr, h.now().UTC())
	// Mint a read handle: return it when action_required so the caller can resume via POST /v1/executions/{id}/rerun after OAuth,
	// and discard the plaintext handle on ordinary ephemeral reads so they remain loggable without enabling runtime GET polling.
	if readHandle, readHandleHash, handleErr := mintRuntimeReadHandle(); handleErr == nil && h.receipts != nil {
		if receipt.Status == runtimeStatusActionRequired {
			receipt.ReadHandle = readHandle
		}
		h.receipts.RecordCompleted(ctx, &storedRuntimeExecution{
			receipt:             receipt,
			principalID:         identity.PrincipalID,
			grantID:             cloneOptionalUUID(identity.GrantID),
			transport:           string(auth.ExecutionTransportRuntime),
			scopeFingerprint:    scopeFingerprint,
			readHandleHash:      readHandleHash,
			resolvedKind:        resolved.Kind,
			resolvedVersion:     resolved.Version,
			resolvedServiceSlug: resolved.ServiceSlug,
			resolvedServiceID:   resolved.ServiceID,
			requestHash:         requestHash,
			canonicalInput:      append([]byte(nil), canonicalInput...),
			requestInput:        cloneAnyMap(input),
			requestSelector:     selector,
			requestPagination:   clonePaginationIntent(pagination),
			providerLatencyMs:   res.ProviderLatencyMs,
		})
	}
	span.SetAttributes(
		attribute.String("execution.id", receipt.ExecutionID.String()),
		attribute.String("execution.status", receipt.Status),
		attribute.Bool("execution.ephemeral_fast_path", true),
	)
	// Mark OTEL span status on logical execution failure without leaking provider payloads.
	if receipt.Error != nil {
		span.SetStatus(codes.Error, receipt.Error.Code)
	}
	writeRESTExecutionJSON(w, http.StatusOK, receipt)
}

// runExecutionAsync executes one pre-resolved request in a tracked bounded goroutine, honors optional Prefer: wait=N,
// and drains cleanly through TokenRuntimeHandler.Stop so shutdown persists indeterminate receipts before DB close.
func (h *TokenRuntimeHandler) runExecutionAsync(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	baseReceipt RuntimeExecutionReceipt,
	readHandle string,
	resolved sandbox.ResolvedFlatOperation,
	execReq sandbox.TokenExecuteRequest,
	waitSeconds int,
) {
	executionID := baseReceipt.ExecutionID
	// Atomically guard against shutdown and register on asyncWG so Stop cannot race goroutine admission.
	h.asyncMu.Lock()
	if h.stopping {
		h.asyncMu.Unlock()
		h.receipts.Delete(ctx, executionID)
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution runtime is shutting down.", true)
		return
	}
	h.asyncWG.Add(1)
	h.asyncMu.Unlock()

	bgCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultAsyncRunTimeout)
	// Bridge graceful Engine shutdown cancellation onto bgCtx without leaking an extra watcher goroutine.
	stopShutdownBridge := context.AfterFunc(h.shutdownCtx, cancel)
	localDone := make(chan struct{})
	go func() {
		defer h.asyncWG.Done()
		defer stopShutdownBridge()
		defer cancel()
		defer close(localDone)
		h.receipts.MarkRunning(bgCtx, executionID)
		res, execErr := h.executor.ExecuteResolved(bgCtx, resolved, execReq)
		// Release the idempotency slot on pre-dispatch errors so callers can retry safely with the same key.
		if isRuntimePreDispatchError(execErr) {
			h.receipts.ReleaseIdempotency(bgCtx, executionID)
		}
		h.finalizeReceipt(bgCtx, baseReceipt, resolved.ServiceSlug, execReq.Selector, res, execErr)
	}()

	// Wait up to waitSeconds when the caller requested a bounded synchronous grace period.
	if waitSeconds > 0 {
		timer := time.NewTimer(time.Duration(waitSeconds) * time.Second)
		defer timer.Stop()
		select {
		case <-localDone:
			// Background execution reached terminal status within the caller's wait budget.
		case <-timer.C:
			// Bounded wait budget elapsed; return the non-terminal receipt for polling.
		case <-r.Context().Done():
			// Caller disconnected while waiting; return whatever snapshot is available.
		}
	}

	snapshot, ok := h.receipts.Snapshot(ctx, executionID)
	// Defensive fallback if receipt was evicted immediately under extreme test caps or transient DB errors.
	if !ok {
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution receipt is unavailable.", true)
		return
	}
	// Preserve caller-supplied Idempotency-Key on the creation response when backed by hash-only storage.
	if snapshot.IdempotencyKey == "" {
		snapshot.IdempotencyKey = baseReceipt.IdempotencyKey
	}
	// Expose the one-time plaintext read_handle on the creation response so callers can poll GET /v1/executions/{id}.
	snapshot.ReadHandle = readHandle
	statusCode := http.StatusAccepted
	// Promote response status to 200 OK when the bounded wait finished with a terminal outcome.
	if isTerminalRuntimeStatus(snapshot.Status) {
		statusCode = http.StatusOK
	}
	writeRESTExecutionJSON(w, statusCode, snapshot)
}

// finalizeReceipt persists the terminal execution result (including in-band OAuth action_required links)
// onto the receipt store and releases any Idempotency-Key fence on action_required so callers can retry cleanly after OAuth.
func (h *TokenRuntimeHandler) finalizeReceipt(
	ctx context.Context,
	base RuntimeExecutionReceipt,
	serviceSlug string,
	selector sandbox.TokenExecutionSelector,
	res sandbox.TokenExecuteResult,
	execErr error,
) RuntimeExecutionReceipt {
	completedAt := h.now().UTC()
	projected := h.buildReceiptWithInBandConnect(ctx, base, serviceSlug, selector, res, execErr, completedAt)
	// When OAuth action_required halted execution before upstream dispatch, detach any Idempotency-Key
	// so the caller can either retry the original keyed call OR call POST /v1/executions/{id}/rerun after connecting.
	if projected.Status == runtimeStatusActionRequired {
		h.receipts.ReleaseIdempotency(ctx, base.ExecutionID)
	}
	receipt, ok := h.receipts.Complete(
		ctx,
		base.ExecutionID,
		projected.Status,
		projected.StatusCode,
		projected.Output,
		projected.ActionRequired,
		projected.BucketID,
		projected.AuthConnectionID,
		projected.Error,
		res.ProviderLatencyMs,
		completedAt,
	)
	// Fall back to the in-memory projected receipt if durable completion encountered a transient write error.
	if !ok {
		return projected
	}
	return receipt
}

// buildReceiptWithInBandConnect upgrades ConnectionRequiredError and ReconnectRequiredError failures
// into status="action_required" with a one-time OAuth authorize_url whenever runtime connect is wired and end_user_ref is present.
func (h *TokenRuntimeHandler) buildReceiptWithInBandConnect(
	ctx context.Context,
	base RuntimeExecutionReceipt,
	serviceSlug string,
	selector sandbox.TokenExecutionSelector,
	res sandbox.TokenExecuteResult,
	execErr error,
	completedAt time.Time,
) RuntimeExecutionReceipt {
	projected := buildTerminalRuntimeReceipt(ctx, base, res, execErr, completedAt)
	// Only attempt in-band OAuth connect link generation on missing/revoked OAuth errors when RuntimeConnectService is wired.
	if execErr == nil || h == nil || h.connect == nil {
		return projected
	}
	action, ok := h.connect.MintActionForExecutionError(ctx, execErr, serviceSlug, selector.AuthType, selector.AuthName, selector.ReturnURL)
	if !ok || action == nil {
		return projected
	}
	retryTrue := true
	msg := "End-user OAuth authorization is required before this operation can run. Open action_required.authorize_url, then retry or rerun this execution."
	// Distinguish re-authorization of an expired/revoked connection from initial connection setup.
	if action.Reason == "reconnect_required" {
		msg = "End-user OAuth re-authorization is required before this operation can run. Open action_required.authorize_url, then retry or rerun this execution."
	}
	projected.Status = runtimeStatusActionRequired
	projected.StatusCode = http.StatusConflict
	projected.ActionRequired = action
	projected.Error = &RuntimeExecutionErrorDetail{
		Code:      action.Reason,
		Message:   msg,
		Retryable: &retryTrue,
	}
	return projected
}

// buildTerminalRuntimeReceipt constructs the canonical terminal RuntimeExecutionReceipt for both durable and ephemeral paths.
func buildTerminalRuntimeReceipt(
	ctx context.Context,
	base RuntimeExecutionReceipt,
	res sandbox.TokenExecuteResult,
	execErr error,
	completedAt time.Time,
) RuntimeExecutionReceipt {
	base.CompletedAt = completedAt.UTC().Format(time.RFC3339Nano)
	base.BucketID = cloneOptionalUUID(res.BucketID)
	base.AuthConnectionID = cloneOptionalUUID(res.AuthConnectionID)
	// Successful execution records canonical output and terminal completed status.
	if execErr == nil {
		statusCode := res.StatusCode
		// Default omitted success status codes from capability runners to HTTP 200.
		if statusCode == 0 {
			statusCode = http.StatusOK
		}
		base.Status = runtimeStatusCompleted
		base.StatusCode = statusCode
		base.Output = cloneRawJSON(res.Output)
		base.Error = nil
		return base
	}
	status, statusCode, detail := classifyRuntimeExecutionFailure(ctx, res.StatusCode, execErr)
	base.Status = status
	base.StatusCode = statusCode
	base.Output = nil
	base.Error = detail
	return base
}

// authenticateRuntimeRequest validates strictly one Authorization: Bearer <execution_token> header,
// enforces effective min(ExpiresAt, ParentExpiresAt) against h.now(), and rejects control-plane API key fallback.
func (h *TokenRuntimeHandler) authenticateRuntimeRequest(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	requireRuntimeTransport bool,
) (auth.ExecutionTokenIdentity, bool) {
	rawToken, ok := strictRuntimeBearerToken(r)
	// Reject absent, duplicate, or malformed Authorization headers without checking X-API-Key.
	if !ok || h.validator == nil {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "authentication_required", "A valid Execution Token bearer credential is required.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	identity, err := h.validator.ValidateExecutionToken(ctx, rawToken)
	// Collapse unknown, expired, and revoked tokens into one opaque 401 response.
	if err != nil {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is invalid or inactive.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	effectiveExp := effectiveRuntimeTokenExpiry(identity)
	// Enforce min(ExpiresAt, ParentExpiresAt) against the handler clock even before validator caches sweep.
	if effectiveExp != nil && !h.now().Before(*effectiveExp) {
		writeRuntimeExecuteError(w, http.StatusUnauthorized, "invalid_execution_token", "The presented Execution Token is invalid or inactive.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	// Reject tokens with zero granted transports fail-closed.
	if len(identity.AllowedTransports) == 0 {
		writeRuntimeExecuteError(w, http.StatusForbidden, "token_transport_forbidden", "This Execution Token has no authorized transports.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	// Enforce explicit "runtime" transport grant on /v1/execute and /v1/executions/* endpoints.
	if requireRuntimeTransport && !identity.AllowsTransport(auth.ExecutionTransportRuntime) {
		writeRuntimeExecuteError(w, http.StatusForbidden, "token_transport_forbidden", "This Execution Token is not authorized for the runtime HTTP transport.", false)
		return auth.ExecutionTokenIdentity{}, false
	}
	return identity, true
}

// strictRuntimeBearerToken extracts exactly one Authorization: Bearer <token> header fail-closed.
func strictRuntimeBearerToken(r *http.Request) (string, bool) {
	values := r.Header.Values("Authorization")
	// Reject missing or duplicate Authorization headers fail-closed.
	if len(values) != 1 {
		return "", false
	}
	raw := strings.TrimSpace(values[0])
	// Require exact RFC 6750 Bearer scheme prefix.
	if len(raw) <= len("Bearer ") || !strings.EqualFold(raw[:len("Bearer ")], "Bearer ") {
		return "", false
	}
	token := strings.TrimSpace(raw[len("Bearer "):])
	// Reject empty tokens or values containing whitespace or line breaks.
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", false
	}
	return token, true
}

// effectiveRuntimeTokenExpiry computes min(identity.ExpiresAt, identity.ParentExpiresAt), or nil if neither expires.
func effectiveRuntimeTokenExpiry(identity auth.ExecutionTokenIdentity) *time.Time {
	var minExp *time.Time
	// Start from the token's own expiration when present.
	if identity.ExpiresAt != nil {
		t := *identity.ExpiresAt
		minExp = &t
	}
	// Cap substitute token validity by its parent token's expiration so children never outlive parents.
	if identity.ParentExpiresAt != nil {
		// Select the earlier timestamp between child and parent deadlines.
		if minExp == nil || identity.ParentExpiresAt.Before(*minExp) {
			t := *identity.ParentExpiresAt
			minExp = &t
		}
	}
	return minExp
}

// isRuntimePreDispatchError distinguishes admission/policy denials (no provider effect) from execution failures.
func isRuntimePreDispatchError(err error) bool {
	// Successful execution has no pre-dispatch error.
	if err == nil {
		return false
	}
	return errors.Is(err, sandbox.ErrTokenOperationForbidden) ||
		errors.Is(err, auth.ErrTokenRateLimitExceeded) ||
		errors.Is(err, auth.ErrTokenConcurrencyLimitExceeded) ||
		errors.Is(err, sandbox.ErrFlatCatalogOperationInvalid) ||
		errors.Is(err, sandbox.ErrFlatCatalogOperationNotFound) ||
		errors.Is(err, sandbox.ErrFlatCatalogVersionNotFound) ||
		errors.Is(err, sandbox.ErrFlatCatalogTargetAmbiguous) ||
		errors.Is(err, sandbox.ErrFlatCatalogUnavailable) ||
		errors.Is(err, sandbox.ErrTokenBucketRequired) ||
		errors.Is(err, sandbox.ErrTokenBucketConflict) ||
		errors.Is(err, sandbox.ErrTokenFixedBindingMissing) ||
		errors.Is(err, sandbox.ErrTokenBindingModeInvalid) ||
		errors.Is(err, sandbox.ErrTokenSelectorInvalid) ||
		errors.Is(err, engine.ErrPaginationIntentInvalid) ||
		errors.Is(err, sandbox.ErrCapabilityExecutorUnavailable) ||
		errors.Is(err, sandbox.ErrNativeDispatcherUnavailable)
}

// writeRuntimeAdmissionError maps pre-dispatch authorization, quota, catalog, and binding failures to exact HTTP codes.
func writeRuntimeAdmissionError(
	w http.ResponseWriter,
	span interface{ SetStatus(codes.Code, string) },
	err error,
) {
	// Route each pre-dispatch rejection sentinel to its stable wire error code without leaking allowlists or secrets.
	switch {
	case errors.Is(err, sandbox.ErrTokenOperationForbidden):
		span.SetStatus(codes.Error, "token_operation_forbidden")
		writeRuntimeExecuteError(w, http.StatusForbidden, "token_operation_forbidden", "The presenting Execution Token does not authorize this operation.", false)
	case errors.Is(err, auth.ErrTokenRateLimitExceeded):
		span.SetStatus(codes.Error, "rate_limit_exceeded")
		writeRuntimeExecuteError(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Execution token per-minute rate limit exceeded.", true)
	case errors.Is(err, auth.ErrTokenConcurrencyLimitExceeded):
		span.SetStatus(codes.Error, "concurrency_limit_exceeded")
		writeRuntimeExecuteError(w, http.StatusTooManyRequests, "concurrency_limit_exceeded", "Execution token concurrency limit exceeded.", true)
	case errors.Is(err, sandbox.ErrTokenBindingModeInvalid):
		span.SetStatus(codes.Error, "invalid_binding_mode")
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_binding_mode", "The presenting Execution Token has an invalid binding mode.", false)
	case errors.Is(err, sandbox.ErrFlatCatalogOperationInvalid), errors.Is(err, sandbox.ErrTokenSelectorInvalid), errors.Is(err, engine.ErrPaginationIntentInvalid):
		span.SetStatus(codes.Error, "invalid_execute_request")
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execute_request", "The execution operation, selector, or pagination control is invalid.", false)
	case errors.Is(err, sandbox.ErrFlatCatalogOperationNotFound), errors.Is(err, sandbox.ErrFlatCatalogVersionNotFound):
		span.SetStatus(codes.Error, "operation_not_found")
		writeRuntimeExecuteError(w, http.StatusNotFound, "operation_not_found", "No active service operation or public capability matches the request.", false)
	case errors.Is(err, sandbox.ErrTokenBucketConflict):
		span.SetStatus(codes.Error, "bucket_conflict")
		writeRuntimeExecuteError(w, http.StatusConflict, "bucket_conflict", "Conflicting credential bucket bindings exist for the target service.", false)
	case errors.Is(err, sandbox.ErrFlatCatalogTargetAmbiguous):
		span.SetStatus(codes.Error, "target_conflict")
		writeRuntimeExecuteError(w, http.StatusConflict, "operation_ambiguous", "Target resolution is ambiguous.", false)
	case errors.Is(err, sandbox.ErrTokenBucketRequired):
		span.SetStatus(codes.Error, "bucket_required")
		writeRuntimeExecuteError(w, http.StatusConflict, "bucket_required", "No credential bucket is bound on this Execution Token for the target service.", false)
	case errors.Is(err, sandbox.ErrTokenFixedBindingMissing):
		span.SetStatus(codes.Error, "fixed_binding_missing")
		writeRuntimeExecuteError(w, http.StatusConflict, "fixed_binding_missing", "This fixed-binding Execution Token has no pinned connection for the target service.", false)
	case errors.Is(err, sandbox.ErrCapabilityExecutorUnavailable), errors.Is(err, sandbox.ErrNativeDispatcherUnavailable), errors.Is(err, sandbox.ErrFlatCatalogUnavailable):
		span.SetStatus(codes.Error, "runtime_unavailable")
		writeRuntimeExecuteError(w, http.StatusServiceUnavailable, "runtime_unavailable", "Execution runtime is unavailable.", true)
	default:
		span.SetStatus(codes.Error, "execution_rejected")
		writeRuntimeExecuteError(w, http.StatusBadRequest, "invalid_execute_request", "The execution request could not be admitted.", false)
	}
}

// classifyRuntimeExecutionFailure projects post-dispatch errors into bounded secret-free receipt failure metadata.
func classifyRuntimeExecutionFailure(
	ctx context.Context,
	providerStatus int,
	err error,
) (status string, statusCode int, detail *RuntimeExecutionErrorDetail) {
	retryFalse := false
	retryTrue := true

	// Interrupted context after dispatch leaves upstream side effects uncertain -> indeterminate.
	if errors.Is(err, context.Canceled) || (ctx != nil && errors.Is(ctx.Err(), context.Canceled)) {
		return runtimeStatusIndeterminate, http.StatusGatewayTimeout, &RuntimeExecutionErrorDetail{
			Code:      "execution_interrupted",
			Message:   "Execution was interrupted while waiting for completion.",
			Retryable: &retryFalse,
		}
	}
	// Distinguish request deadline expiration as retryable timeout failure.
	if errors.Is(err, context.DeadlineExceeded) {
		return runtimeStatusFailed, http.StatusGatewayTimeout, &RuntimeExecutionErrorDetail{
			Code:      "execution_timeout",
			Message:   "Execution timed out before completion.",
			Retryable: &retryTrue,
		}
	}
	var statusErr *sandbox.PhysicalResponseStatusError
	// Project only the bounded upstream HTTP status class, never raw upstream provider bodies.
	if errors.As(err, &statusErr) {
		retryable := statusErr.StatusCode == http.StatusTooManyRequests || statusErr.StatusCode >= 500
		return runtimeStatusFailed, statusErr.StatusCode, &RuntimeExecutionErrorDetail{
			Code:      "upstream_http_error",
			Message:   "The upstream provider returned a non-success HTTP status.",
			Retryable: &retryable,
		}
	}
	var missingCred *sandbox.CredentialMaterialMissingError
	// Map missing static credentials into non-retryable conflict guidance.
	if errors.As(err, &missingCred) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "bucket_credentials_missing",
			Message:   "Required provider credentials are not configured in the bound bucket.",
			Retryable: &retryFalse,
		}
	}
	var connReq *sandbox.ConnectionRequiredError
	// Map missing end-user OAuth connection into non-retryable conflict guidance.
	if errors.As(err, &connReq) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "connection_required",
			Message:   "A connected OAuth/OIDC authorization is required.",
			Retryable: &retryFalse,
		}
	}
	var reconnReq *sandbox.ReconnectRequiredError
	// Map revoked/unusable OAuth grants into reconnect_required without exposing tokens.
	if errors.As(err, &reconnReq) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "reconnect_required",
			Message:   "The connected OAuth/OIDC authorization must be reauthorized.",
			Retryable: &retryFalse,
		}
	}
	var resReq *sandbox.ResourceSelectionRequiredError
	// Map ambiguous or missing provider tenant resource selection into non-retryable conflict guidance.
	if errors.As(err, &resReq) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "resource_selection_required",
			Message:   "A provider resource must be selected for this connection.",
			Retryable: &retryFalse,
		}
	}
	// Surface async RPM quota exhaustion as retryable 429 on receipt inspection.
	if errors.Is(err, auth.ErrTokenRateLimitExceeded) {
		return runtimeStatusFailed, http.StatusTooManyRequests, &RuntimeExecutionErrorDetail{
			Code:      "rate_limit_exceeded",
			Message:   "Execution token per-minute rate limit exceeded.",
			Retryable: &retryTrue,
		}
	}
	// Surface async concurrency quota exhaustion as retryable 429 on receipt inspection.
	if errors.Is(err, auth.ErrTokenConcurrencyLimitExceeded) {
		return runtimeStatusFailed, http.StatusTooManyRequests, &RuntimeExecutionErrorDetail{
			Code:      "concurrency_limit_exceeded",
			Message:   "Execution token concurrency limit exceeded.",
			Retryable: &retryTrue,
		}
	}
	// Surface async authorization denials cleanly without falling through to 502.
	if errors.Is(err, sandbox.ErrTokenOperationForbidden) {
		return runtimeStatusFailed, http.StatusForbidden, &RuntimeExecutionErrorDetail{
			Code:      "token_operation_forbidden",
			Message:   "The presenting Execution Token does not authorize this operation.",
			Retryable: &retryFalse,
		}
	}
	// Surface missing bucket bindings on async execution receipts accurately.
	if errors.Is(err, sandbox.ErrTokenBucketRequired) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "bucket_required",
			Message:   "No credential bucket is bound on this Execution Token for the target service.",
			Retryable: &retryFalse,
		}
	}
	// Surface conflicting bucket bindings on async execution receipts accurately.
	if errors.Is(err, sandbox.ErrTokenBucketConflict) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "bucket_conflict",
			Message:   "Conflicting credential bucket bindings exist for the target service.",
			Retryable: &retryFalse,
		}
	}
	// Surface ambiguous flat-catalog targets on async receipts accurately.
	if errors.Is(err, sandbox.ErrFlatCatalogTargetAmbiguous) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "operation_ambiguous",
			Message:   "Target resolution is ambiguous.",
			Retryable: &retryFalse,
		}
	}
	// Surface missing fixed OAuth bindings on async receipts accurately.
	if errors.Is(err, sandbox.ErrTokenFixedBindingMissing) {
		return runtimeStatusFailed, http.StatusConflict, &RuntimeExecutionErrorDetail{
			Code:      "fixed_binding_missing",
			Message:   "This fixed-binding Execution Token has no pinned connection for the target service.",
			Retryable: &retryFalse,
		}
	}
	// Surface invalid binding modes on async receipts accurately.
	if errors.Is(err, sandbox.ErrTokenBindingModeInvalid) {
		return runtimeStatusFailed, http.StatusBadRequest, &RuntimeExecutionErrorDetail{
			Code:      "invalid_binding_mode",
			Message:   "The presenting Execution Token has an invalid binding mode.",
			Retryable: &retryFalse,
		}
	}
	// Surface selector, operation syntax, or pagination validation failures on async receipts accurately.
	if errors.Is(err, sandbox.ErrTokenSelectorInvalid) || errors.Is(err, sandbox.ErrFlatCatalogOperationInvalid) || errors.Is(err, engine.ErrPaginationIntentInvalid) {
		return runtimeStatusFailed, http.StatusBadRequest, &RuntimeExecutionErrorDetail{
			Code:      "invalid_execute_request",
			Message:   "The execution operation, selector, or pagination control is invalid.",
			Retryable: &retryFalse,
		}
	}
	// Surface missing operations or unsatisfied version pins on async receipts accurately.
	if errors.Is(err, sandbox.ErrFlatCatalogOperationNotFound) || errors.Is(err, sandbox.ErrFlatCatalogVersionNotFound) {
		return runtimeStatusFailed, http.StatusNotFound, &RuntimeExecutionErrorDetail{
			Code:      "operation_not_found",
			Message:   "No active service operation or public capability matches the request.",
			Retryable: &retryFalse,
		}
	}
	// Surface unwired capability, native dispatcher, or catalog dependencies as retryable 503.
	if errors.Is(err, sandbox.ErrCapabilityExecutorUnavailable) || errors.Is(err, sandbox.ErrNativeDispatcherUnavailable) || errors.Is(err, sandbox.ErrFlatCatalogUnavailable) {
		return runtimeStatusFailed, http.StatusServiceUnavailable, &RuntimeExecutionErrorDetail{
			Code:      "runtime_unavailable",
			Message:   "Execution runtime is unavailable.",
			Retryable: &retryTrue,
		}
	}
	// Classify oversized upstream responses cleanly.
	if errors.Is(err, sandbox.ErrPhysicalResponseTooLarge) {
		return runtimeStatusFailed, http.StatusBadGateway, &RuntimeExecutionErrorDetail{
			Code:      "upstream_response_too_large",
			Message:   "The upstream provider response exceeded Engine's size limit.",
			Retryable: &retryFalse,
		}
	}
	// Classify malformed non-JSON upstream payloads cleanly.
	if errors.Is(err, sandbox.ErrPhysicalResponseNotJSON) {
		return runtimeStatusFailed, http.StatusBadGateway, &RuntimeExecutionErrorDetail{
			Code:      "upstream_response_invalid",
			Message:   "The upstream provider returned a non-JSON response.",
			Retryable: &retryFalse,
		}
	}
	// Classify fail-closed PII hook blocks distinctly without exposing raw payloads or plugin diagnostics.
	if errors.Is(err, sandbox.ErrPIIHookBlocked) {
		return runtimeStatusFailed, http.StatusBadGateway, &RuntimeExecutionErrorDetail{
			Code:      "pii_hook_blocked",
			Message:   "Execution was blocked by a post-call PII policy hook.",
			Retryable: &retryFalse,
		}
	}
	codeStatus := providerStatus
	// Default unspecified post-dispatch failure status codes to HTTP 502 Bad Gateway.
	if codeStatus == 0 {
		codeStatus = http.StatusBadGateway
	}
	return runtimeStatusFailed, codeStatus, &RuntimeExecutionErrorDetail{
		Code:      "execution_failed",
		Message:   "Execution did not complete successfully.",
		Retryable: &retryFalse,
	}
}

// writeRuntimeExecuteError writes a bounded, sanitized runtime JSON error envelope matching @fused/runtime.
func writeRuntimeExecuteError(w http.ResponseWriter, status int, code, message string, retryable bool) {
	writeRESTExecutionJSON(w, status, map[string]any{
		"error": map[string]any{
			"code":      code,
			"message":   message,
			"retryable": retryable,
		},
	})
}

// parseRuntimeInputObject validates and canonicalizes the optional JSON object input field on POST /v1/execute.
func parseRuntimeInputObject(raw json.RawMessage) (map[string]any, []byte, error) {
	trimmed := bytes.TrimSpace(raw)
	// Treat omitted or explicit JSON null input as an empty object for parameterless operations.
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, []byte("{}"), nil
	}
	canonical, err := canonicaljson.Canonicalize(trimmed)
	// Reject duplicate keys or malformed JSON before unpacking.
	if err != nil {
		return nil, nil, err
	}
	var obj map[string]any
	// Require a plain JSON object rather than arrays or scalar primitives.
	if err := json.Unmarshal(canonical, &obj); err != nil || obj == nil {
		return nil, nil, errors.New("input must be a JSON object")
	}
	return obj, canonical, nil
}

// parseRuntimeIdempotencyHeader validates an optional printable-ASCII Idempotency-Key HTTP header.
func parseRuntimeIdempotencyHeader(r *http.Request) (string, error) {
	values := r.Header.Values("Idempotency-Key")
	// Omitted header disables idempotency deduplication for this request.
	if len(values) == 0 {
		return "", nil
	}
	// Reject ambiguous duplicate Idempotency-Key headers fail-closed.
	if len(values) != 1 {
		return "", errors.New("multiple Idempotency-Key headers")
	}
	key := strings.TrimSpace(values[0])
	// Reject empty, oversized, or non-printable-ASCII header values.
	if key == "" || len(key) > maxRuntimeIdempotencyKeyLen {
		return "", errors.New("invalid Idempotency-Key length")
	}
	for i := 0; i < len(key); i++ {
		// Reject whitespace, control bytes, and non-ASCII characters in Idempotency-Key headers.
		if key[i] < 0x21 || key[i] > 0x7e {
			return "", errors.New("Idempotency-Key must be printable ASCII without spaces")
		}
	}
	return key, nil
}

// runtimePreferOptions holds parsed RFC 7240 Prefer controls for async and bounded wait execution.
type runtimePreferOptions struct {
	respondAsync bool
	waitSeconds  int
}

// parseRuntimePreferHeader parses optional `respond-async` and `wait=<0..30>` tokens from the Prefer header.
func parseRuntimePreferHeader(r *http.Request) (runtimePreferOptions, error) {
	values := r.Header.Values("Prefer")
	// Omitted Prefer header selects standard synchronous execution.
	if len(values) == 0 {
		return runtimePreferOptions{}, nil
	}
	var opts runtimePreferOptions
	for _, header := range values {
		for _, part := range strings.Split(header, ",") {
			token := strings.TrimSpace(part)
			// Skip empty comma-separated segments cleanly.
			if token == "" {
				continue
			}
			// Ignore RFC 7240 preference parameters after ';' on individual directives.
			directive, _, _ := strings.Cut(token, ";")
			directive = strings.TrimSpace(directive)
			// Enable non-blocking async dispatch when respond-async is requested.
			if strings.EqualFold(directive, "respond-async") {
				opts.respondAsync = true
				continue
			}
			key, val, hasEq := strings.Cut(directive, "=")
			// Parse bounded wait=<seconds> preference when supplied.
			if hasEq && strings.EqualFold(strings.TrimSpace(key), "wait") {
				sec, err := strconv.Atoi(strings.TrimSpace(val))
				// Enforce Engine's 0..30 second bounded wait window strictly.
				if err != nil || sec < 0 || sec > maxRuntimeWaitSeconds {
					return runtimePreferOptions{}, errors.New("invalid wait preference")
				}
				opts.waitSeconds = sec
			}
		}
	}
	return opts, nil
}

// mintRuntimeReadHandle generates a 64-lowercase-hex random read handle and its SHA-256 hex digest.
func mintRuntimeReadHandle() (plaintext string, digest string, err error) {
	var raw [32]byte
	// Source read handles strictly from OS CSPRNG so receipt handles remain unguessable.
	if _, err := rand.Read(raw[:]); err != nil {
		return "", "", err
	}
	plaintext = hex.EncodeToString(raw[:])
	sum := sha256.Sum256([]byte(plaintext))
	return plaintext, hex.EncodeToString(sum[:]), nil
}

// parseRuntimeReadHandleHeader validates optional X-Execution-Read-Handle headers strictly:
// absent returns (present=false, nil); duplicate or non-64-lowercase-hex returns an error (HTTP 400).
func parseRuntimeReadHandleHeader(r *http.Request) (digest string, present bool, err error) {
	values := r.Header.Values("X-Execution-Read-Handle")
	// Treat missing headers distinctly from malformed headers so handlers return uniform 404 on absence.
	if len(values) == 0 {
		return "", false, nil
	}
	// Reject ambiguous duplicate read-handle headers fail-closed.
	if len(values) != 1 {
		return "", true, errors.New("multiple X-Execution-Read-Handle headers")
	}
	raw := values[0]
	// Enforce exact 64-lowercase-hex random credential grammar matching Engine execution results.
	if len(raw) != runtimeReadHandleHexLen {
		return "", true, errors.New("X-Execution-Read-Handle must be 64 lowercase hex characters")
	}
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		// Reject uppercase hex, whitespace, control characters, and non-hex characters.
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", true, errors.New("X-Execution-Read-Handle must be lowercase hex")
		}
	}
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:]), true, nil
}

// validateOptionalRerunBody bounds and validates the optional POST /v1/executions/{id}/rerun request body,
// permitting only an empty body or an empty JSON object `{}` with zero unknown fields.
func validateOptionalRerunBody(w http.ResponseWriter, r *http.Request) error {
	// Treat nil bodies (e.g. direct httptest requests without a body) as valid empty reruns.
	if r.Body == nil {
		return nil
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRuntimeRerunBodyBytes))
	// Reject oversized or unreadable rerun payloads fail-closed.
	if err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(raw)
	// Allow completely empty POST bodies cleanly.
	if len(trimmed) == 0 {
		return nil
	}
	var emptyObj struct{}
	// Allow only `{}` with strict unknown-field rejection so callers cannot sneak override payloads into rerun.
	return decodeOneStrictJSON(bytes.NewReader(trimmed), &emptyObj)
}

// computeRuntimeScopeFingerprint derives a canonical SHA-256 fingerprint combining the resolved bucket scope,
// token BindingMode, and sorted fixed bindings so sibling substitutes and distinct buckets never share receipts.
func computeRuntimeScopeFingerprint(
	identity auth.ExecutionTokenIdentity,
	kind sandbox.FlatCatalogKind,
	serviceSlug string,
	serviceID uuid.UUID,
) (string, error) {
	// Reject invalid binding modes fail-closed before deriving any cache or ownership scope.
	if !identity.BindingMode.Valid() {
		return "", sandbox.ErrTokenBindingModeInvalid
	}

	type bucketPair struct {
		Key      string `json:"k"`
		BucketID string `json:"b"`
	}
	type bindingTuple struct {
		ServiceID        string `json:"s"`
		AuthName         string `json:"a"`
		AuthConnectionID string `json:"c"`
		ResourceID       string `json:"r,omitempty"`
	}

	var resolvedBucket string
	var defaultBucket string
	var serviceBuckets []bucketPair

	// Scope native service executions to their exact resolved outbound bucket; scope capability apps to their full sorted bucket bindings.
	if kind == sandbox.FlatCatalogKindService {
		bID, err := sandbox.ResolveTokenServiceBucket(identity, serviceSlug, serviceID)
		// Propagate conflicting or nil per-service bucket overrides fail-closed.
		if err != nil {
			return "", err
		}
		resolvedBucket = bID.String()
	} else {
		// Record default bucket when bound on capability-app executions.
		if identity.DefaultBucketID != nil && *identity.DefaultBucketID != uuid.Nil {
			defaultBucket = identity.DefaultBucketID.String()
		}
		serviceBuckets = make([]bucketPair, 0, len(identity.ServiceBuckets))
		for rawKey, bID := range identity.ServiceBuckets {
			serviceBuckets = append(serviceBuckets, bucketPair{
				Key:      strings.ToLower(strings.TrimSpace(rawKey)),
				BucketID: bID.String(),
			})
		}
		// Sort normalized service bucket pairs canonically so map iteration order never perturbs the fingerprint.
		sort.Slice(serviceBuckets, func(i, j int) bool {
			// Order primarily by normalized service key, breaking ties by bucket UUID.
			if serviceBuckets[i].Key != serviceBuckets[j].Key {
				return serviceBuckets[i].Key < serviceBuckets[j].Key
			}
			return serviceBuckets[i].BucketID < serviceBuckets[j].BucketID
		})
	}

	bindings := make([]bindingTuple, 0, len(identity.Bindings))
	for _, b := range identity.Bindings {
		var resStr string
		// Preserve pinned resource ID when locked on a fixed binding row.
		if b.ResourceID != nil && *b.ResourceID != uuid.Nil {
			resStr = b.ResourceID.String()
		}
		bindings = append(bindings, bindingTuple{
			ServiceID:        b.ServiceID.String(),
			AuthName:         b.AuthName,
			AuthConnectionID: b.AuthConnectionID.String(),
			ResourceID:       resStr,
		})
	}
	// Sort fixed binding tuples deterministically across DB return ordering.
	sort.Slice(bindings, func(i, j int) bool {
		// Order first by service UUID.
		if bindings[i].ServiceID != bindings[j].ServiceID {
			return bindings[i].ServiceID < bindings[j].ServiceID
		}
		// Order next by auth scheme name.
		if bindings[i].AuthName != bindings[j].AuthName {
			return bindings[i].AuthName < bindings[j].AuthName
		}
		// Order next by pinned connection UUID, then optional resource UUID.
		if bindings[i].AuthConnectionID != bindings[j].AuthConnectionID {
			return bindings[i].AuthConnectionID < bindings[j].AuthConnectionID
		}
		return bindings[i].ResourceID < bindings[j].ResourceID
	})

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Kind                     sandbox.FlatCatalogKind         `json:"kind"`
		ResolvedBucket           string                          `json:"resolved_bucket,omitempty"`
		DefaultBucket            string                          `json:"default_bucket,omitempty"`
		ServiceBuckets           []bucketPair                    `json:"service_buckets,omitempty"`
		BindingMode              store.ExecutionTokenBindingMode `json:"binding_mode"`
		Bindings                 []bindingTuple                  `json:"bindings,omitempty"`
		VerifiedActorFingerprint string                          `json:"actor_sfp,omitempty"`
	}{
		Kind:                     kind,
		ResolvedBucket:           resolvedBucket,
		DefaultBucket:            defaultBucket,
		ServiceBuckets:           serviceBuckets,
		BindingMode:              identity.BindingMode,
		Bindings:                 bindings,
		VerifiedActorFingerprint: strings.TrimSpace(identity.VerifiedActorFingerprint),
	})
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:]), nil
}

// computeRuntimeRequestHash derives a deterministic, non-HTML-escaped SHA-256 request fingerprint
// incorporating canonical operation, resolved target version, RFC 8785 canonical input, selector, and pagination.
func computeRuntimeRequestHash(
	operation string,
	version string,
	canonicalInput []byte,
	selector sandbox.TokenExecutionSelector,
	pagination *engine.PaginationIntent,
) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(struct {
		Operation  string                         `json:"operation"`
		Version    string                         `json:"version"`
		Input      json.RawMessage                `json:"input"`
		Selector   sandbox.TokenExecutionSelector `json:"selector"`
		Pagination *engine.PaginationIntent       `json:"pagination,omitempty"`
	}{
		Operation:  operation,
		Version:    version,
		Input:      canonicalInput,
		Selector:   selector,
		Pagination: pagination,
	})
	sum := sha256.Sum256(buf.Bytes())
	return hex.EncodeToString(sum[:])
}

// isProtectedRuntimeFenceStatus reports whether a receipt status represents active work or an
// indeterminate side-effect fence that must never be evicted by capacity or TTL sweeps.
func isProtectedRuntimeFenceStatus(status string) bool {
	// Active executions and indeterminate fences stay pinned until explicitly settled or inspected.
	switch status {
	case runtimeStatusQueued, runtimeStatusPending, runtimeStatusRunning, runtimeStatusIndeterminate:
		return true
	default:
		return false
	}
}

// isTerminalRuntimeStatus reports whether a receipt lifecycle status has settled permanently.
func isTerminalRuntimeStatus(status string) bool {
	// Completed, failed, indeterminate, and action_required outcomes are settled terminal states eligible for rerun/expiry.
	switch status {
	case runtimeStatusCompleted, runtimeStatusFailed, runtimeStatusIndeterminate, runtimeStatusActionRequired:
		return true
	default:
		return false
	}
}

// recordRuntimeTokenSpanAttrs attaches secret-free token lineage metadata to HTTP handler OTEL spans.
func recordRuntimeTokenSpanAttrs(span interface{ SetAttributes(...attribute.KeyValue) }, identity auth.ExecutionTokenIdentity) {
	attrs := []attribute.KeyValue{
		attribute.String("token.id", identity.TokenID.String()),
		attribute.String("token.principal_id", identity.PrincipalID.String()),
	}
	// Include parent token ID for substitute tokens without ever recording credentials or allowlists.
	if identity.ParentTokenID != nil && *identity.ParentTokenID != uuid.Nil {
		attrs = append(attrs, attribute.String("token.parent_id", identity.ParentTokenID.String()))
	}
	span.SetAttributes(attrs...)
}

// cloneRuntimeReceipt deep-copies mutable fields of a RuntimeExecutionReceipt.
func cloneRuntimeReceipt(src RuntimeExecutionReceipt) RuntimeExecutionReceipt {
	src.Output = cloneRawJSON(src.Output)
	src.ActionRequired = cloneActionRequired(src.ActionRequired)
	src.Error = cloneErrorDetail(src.Error)
	src.BucketID = cloneOptionalUUID(src.BucketID)
	src.ParentTokenID = cloneOptionalUUID(src.ParentTokenID)
	src.AuthConnectionID = cloneOptionalUUID(src.AuthConnectionID)
	return src
}

// cloneActionRequired deep-copies an optional RuntimeActionRequired pointer.
func cloneActionRequired(src *RuntimeActionRequired) *RuntimeActionRequired {
	// Preserve nil pointers when no end-user action is required.
	if src == nil {
		return nil
	}
	copied := *src
	return &copied
}

// marshalOptionalActionRequired encodes an optional RuntimeActionRequired payload to JSONB bytes.
func marshalOptionalActionRequired(action *RuntimeActionRequired) ([]byte, error) {
	// Omit JSONB column when no action_required payload is attached.
	if action == nil {
		return nil, nil
	}
	return json.Marshal(action)
}

// unmarshalOptionalActionRequired decodes persisted action_required JSONB bytes back into RuntimeActionRequired.
func unmarshalOptionalActionRequired(raw []byte) *RuntimeActionRequired {
	// Return nil cleanly when no action_required metadata was stored.
	if len(raw) == 0 {
		return nil
	}
	var out RuntimeActionRequired
	if err := json.Unmarshal(raw, &out); err != nil || out.Type == "" {
		return nil
	}
	return &out
}

// cloneRawJSON copies raw JSON bytes defensively.
func cloneRawJSON(src json.RawMessage) json.RawMessage {
	// Preserve nil when output bytes are empty.
	if len(src) == 0 {
		return nil
	}
	return append(json.RawMessage(nil), src...)
}

// cloneErrorDetail deep-copies an optional RuntimeExecutionErrorDetail pointer.
func cloneErrorDetail(src *RuntimeExecutionErrorDetail) *RuntimeExecutionErrorDetail {
	// Preserve nil error pointers on successful receipts.
	if src == nil {
		return nil
	}
	copied := *src
	// Deep-copy the nullable Retryable flag to keep receipts immutable across readers.
	if src.Retryable != nil {
		b := *src.Retryable
		copied.Retryable = &b
	}
	return &copied
}

// cloneOptionalUUID deep-copies a nullable UUID pointer.
func cloneOptionalUUID(src *uuid.UUID) *uuid.UUID {
	// Preserve nil UUID pointers without allocating.
	if src == nil {
		return nil
	}
	copied := *src
	return &copied
}

// clonePaginationIntent deep-copies a nullable engine.PaginationIntent pointer.
func clonePaginationIntent(src *engine.PaginationIntent) *engine.PaginationIntent {
	// Preserve nil pagination intent when callers omitted page limits.
	if src == nil {
		return nil
	}
	copied := *src
	return &copied
}

// cloneAnyMap deep-copies a JSON-compatible map via JSON round-trip so callers cannot mutate stored rerun inputs.
func cloneAnyMap(src map[string]any) map[string]any {
	// Return a fresh empty map for empty inputs.
	if len(src) == 0 {
		return map[string]any{}
	}
	encoded, err := json.Marshal(src)
	// Fall back to an empty map defensively if serialization fails.
	if err != nil {
		return map[string]any{}
	}
	var out map[string]any
	// Require a valid JSON object copy for rerun input replay.
	if err := json.Unmarshal(encoded, &out); err != nil || out == nil {
		return map[string]any{}
	}
	return out
}

// writeRESTExecutionJSON emits one non-streaming JSON response with no-store cache headers.
func writeRESTExecutionJSON(writer http.ResponseWriter, statusCode int, value any) {
	writer.Header().Set("Content-Type", "application/json; charset=utf-8")
	writer.Header().Set("Cache-Control", "no-store")
	writer.Header().Set("X-Content-Type-Options", "nosniff")
	writer.WriteHeader(statusCode)
	encoder := json.NewEncoder(writer)
	encoder.SetEscapeHTML(false)
	_ = encoder.Encode(value)
}
