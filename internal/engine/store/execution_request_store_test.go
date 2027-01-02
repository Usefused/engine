package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// sha256Hex returns a canonical 64-character SHA-256 hex digest for deterministic test keys and handles.
func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// strPtr allocates a string pointer for optional ExecutionRequestRecord fields in tests.
func strPtr(v string) *string {
	return &v
}

// TestPrepareExecutionRequestForReserveValidation verifies required fields, status/kind constraints,
// blank idempotency hash normalization, and safe defaults before reaching SQL.
func TestPrepareExecutionRequestForReserveValidation(t *testing.T) {
	validBase := ExecutionRequestRecord{
		PrincipalID:        uuid.New(),
		TokenID:            uuid.New(),
		ScopeFingerprint:   sha256Hex("scope-a"),
		Operation:          "acme-billing:createRefund",
		OperationKind:      ExecutionRequestKindService,
		OperationVersion:   "1.0.0",
		IdempotencyKeyHash: strPtr("   "),
		RequestHash:        sha256Hex("req-1"),
		ReadHandleHash:     sha256Hex("handle-1"),
	}

	// Blank idempotency hash normalizes to nil, empty input defaults to "{}", status to "running", and attempt to 1.
	prepared, err := prepareExecutionRequestForReserve(validBase)
	require.NoError(t, err)
	require.NotEqual(t, uuid.Nil, prepared.ExecutionID)
	require.Nil(t, prepared.IdempotencyKeyHash)
	require.Equal(t, []byte("{}"), prepared.CanonicalInput)
	require.Equal(t, ExecutionRequestStatusRunning, prepared.Status)
	require.Equal(t, 1, prepared.Attempt)
	require.Equal(t, 200, prepared.StatusCode)
	require.False(t, prepared.ExpiresAt.IsZero())

	// Missing ownership/hashes, non-64-hex digests, invalid operation_kind, or terminal initial status must fail closed.
	validScope := sha256Hex("valid-scope")
	validReq := sha256Hex("valid-req")
	validHandle := sha256Hex("valid-handle")
	invalidCases := []ExecutionRequestRecord{
		{TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "service", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "service", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: "", Operation: "a:b", OperationKind: "service", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: "not-a-sha256", Operation: "a:b", OperationKind: "service", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "", OperationKind: "service", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "workflow", RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "app", RequestHash: "short-hash", ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "app", RequestHash: validReq, ReadHandleHash: "UPPERCASE" + validHandle[9:]},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "app", IdempotencyKeyHash: strPtr("plaintext-idem-key"), RequestHash: validReq, ReadHandleHash: validHandle},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "app", RequestHash: validReq, ReadHandleHash: validHandle, Status: ExecutionRequestStatusCompleted},
		{PrincipalID: uuid.New(), TokenID: uuid.New(), ScopeFingerprint: validScope, Operation: "a:b", OperationKind: "app", RequestHash: validReq, ReadHandleHash: validHandle, Status: ExecutionRequestStatusIndeterminate},
	}
	for _, candidate := range invalidCases {
		// Each invalid record must be rejected before issuing SQL.
		_, err := prepareExecutionRequestForReserve(candidate)
		require.ErrorIs(t, err, ErrExecutionRequestInvalid)
	}
}

// TestExecutionRequestStatusHelpersAndErrorMapping checks terminal/expirable state classification and PG SQLSTATE translation.
func TestExecutionRequestStatusHelpersAndErrorMapping(t *testing.T) {
	// Terminal status set strictly contains completed, failed, and indeterminate.
	require.True(t, isTerminalExecutionRequestStatus(ExecutionRequestStatusCompleted))
	require.True(t, isTerminalExecutionRequestStatus(ExecutionRequestStatusFailed))
	require.True(t, isTerminalExecutionRequestStatus(ExecutionRequestStatusIndeterminate))
	require.False(t, isTerminalExecutionRequestStatus(ExecutionRequestStatusQueued))
	require.False(t, isTerminalExecutionRequestStatus(ExecutionRequestStatusRunning))

	// Only completed and failed are safe to expire; indeterminate and active rows are never auto-evicted.
	require.True(t, isExpirableExecutionRequestStatus(ExecutionRequestStatusCompleted))
	require.True(t, isExpirableExecutionRequestStatus(ExecutionRequestStatusFailed))
	require.False(t, isExpirableExecutionRequestStatus(ExecutionRequestStatusIndeterminate))
	require.False(t, isExpirableExecutionRequestStatus(ExecutionRequestStatusQueued))
	require.False(t, isExpirableExecutionRequestStatus(ExecutionRequestStatusRunning))

	// SQLSTATE translations map check and unique violations cleanly while preserving transport errors.
	require.ErrorIs(t, mapExecutionRequestPGError(&pgconn.PgError{Code: "23514"}), ErrExecutionRequestInvalid)
	require.ErrorIs(t, mapExecutionRequestPGError(&pgconn.PgError{Code: "23505"}), ErrExecutionInProgress)
	sentinel := errors.New("connection reset")
	require.ErrorIs(t, mapExecutionRequestPGError(sentinel), sentinel)
}

// TestPostgresExecutionRequestStore verifies atomic cross-replica 20-goroutine concurrency,
// cross-user and cross-bucket scope isolation, read-handle verification, Delete/ReleaseIdempotency guards,
// and indeterminate fence survival across CleanupExpired and ReserveOrReplay against live PostgreSQL.
func TestPostgresExecutionRequestStore(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Skip live database assertions unless DATABASE_URL is supplied by the test environment.
	if dbURL == "" {
		t.Skip("Skipping Postgres execution request store test: DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.InitEnginePostgres(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	require.NoError(t, db.InitExecutionRequestSchema(ctx, pool))

	// Construct TWO independent store instances (one direct, one via NewCachedStore) simulating two Engine replicas.
	storeA := NewPostgresStore(pool)
	storeB := NewCachedStore(NewPostgresStore(pool), nil)
	repoA := storeA.(ExecutionRequestStore).ExecutionRequests()
	repoB := storeB.(ExecutionRequestStore).ExecutionRequests()
	require.NotNil(t, repoA)
	require.NotNil(t, repoB)

	// 1. 20-goroutine concurrent race across TWO independent store instances on one Idempotency-Key:
	//    proves EXACTLY 1 provider execution + 19 replays / ErrExecutionInProgress conflicts!
	racePrincipal := uuid.New()
	raceToken := uuid.New()
	raceScope := sha256Hex("principal-race:bucket-prod:fixed-cust-1")
	raceKeyHash := sha256Hex("idem-race-key-20")
	raceReqHash := sha256Hex("acme-billing:createRefund|1.0.0|{\"invoiceId\":\"inv_race\"}")

	const goroutines = 20
	startBarrier := make(chan struct{})
	var providerExecutions atomic.Int32
	var inProgressConflicts atomic.Int32
	var replayedHits atomic.Int32
	var winnerExecID atomic.Value
	var winnerHandleHash atomic.Value
	var unexpectedErrs sync.Mutex
	var errList []error

	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		// Split goroutines evenly across Replica A and Replica B store instances.
		repo := repoA
		if i%2 == 1 {
			repo = repoB
		}
		go func(idx int, target ExecutionRequestRepository) {
			defer wg.Done()
			<-startBarrier
			execID := uuid.New()
			handleHash := sha256Hex(fmt.Sprintf("race-handle-%d-%s", idx, execID))
			rec, replayed, reserveErr := target.ReserveOrReplay(ctx, ExecutionRequestRecord{
				ExecutionID:        execID,
				PrincipalID:        racePrincipal,
				TokenID:            raceToken,
				ScopeFingerprint:   raceScope,
				Operation:          "acme-billing:createRefund",
				OperationKind:      ExecutionRequestKindService,
				OperationVersion:   "1.0.0",
				ServiceSlug:        "acme-billing",
				IdempotencyKeyHash: strPtr(raceKeyHash),
				RequestHash:        raceReqHash,
				CanonicalInput:     []byte(`{"invoiceId":"inv_race"}`),
				ReadHandleHash:     handleHash,
				Status:             ExecutionRequestStatusRunning,
				ExpiresAt:          time.Now().UTC().Add(time.Hour),
			})
			// Classify each concurrent contender into winner, in-progress conflict, or terminal replay.
			switch {
			case errors.Is(reserveErr, ErrExecutionInProgress):
				inProgressConflicts.Add(1)
			case reserveErr != nil:
				unexpectedErrs.Lock()
				errList = append(errList, reserveErr)
				unexpectedErrs.Unlock()
			case replayed:
				replayedHits.Add(1)
				require.Equal(t, ExecutionRequestStatusCompleted, rec.Status)
			default:
				// Winner simulates provider side effect while contenders are actively racing.
				providerExecutions.Add(1)
				winnerExecID.Store(execID)
				winnerHandleHash.Store(handleHash)
				time.Sleep(40 * time.Millisecond)
				completed, compErr := target.Complete(ctx, execID, ExecutionRequestTerminalState{
					Status:      ExecutionRequestStatusCompleted,
					StatusCode:  200,
					OutputJSON:  []byte(`{"refundId":"rf_race_1"}`),
					CompletedAt: time.Now().UTC(),
				})
				// Track any completion error cleanly outside the assertion goroutine.
				if compErr != nil {
					unexpectedErrs.Lock()
					errList = append(errList, compErr)
					unexpectedErrs.Unlock()
				} else if completed.Status != ExecutionRequestStatusCompleted {
					unexpectedErrs.Lock()
					errList = append(errList, fmt.Errorf("unexpected completed status: %s", completed.Status))
					unexpectedErrs.Unlock()
				}
			}
		}(i, repo)
	}
	close(startBarrier)
	wg.Wait()

	require.Empty(t, errList, "concurrent ReserveOrReplay must produce zero unexpected errors")
	require.Equal(t, int32(1), providerExecutions.Load(), "exactly 1 provider execution must occur across 20 concurrent contenders")
	require.Equal(t, int32(goroutines-1), inProgressConflicts.Load()+replayedHits.Load(), "all 19 losers must receive either ErrExecutionInProgress or terminal replay")

	// Replica B replaying the completed key returns replayed=true with the exact committed output.
	wonID := winnerExecID.Load().(uuid.UUID)
	wonHandle := winnerHandleHash.Load().(string)
	replayedRec, wasReplayed, err := repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID:        uuid.New(),
		PrincipalID:        racePrincipal,
		TokenID:            raceToken,
		ScopeFingerprint:   raceScope,
		Operation:          "acme-billing:createRefund",
		OperationKind:      ExecutionRequestKindService,
		OperationVersion:   "1.0.0",
		IdempotencyKeyHash: strPtr(raceKeyHash),
		RequestHash:        raceReqHash,
		ReadHandleHash:     sha256Hex("unused-replay-handle"),
		Status:             ExecutionRequestStatusRunning,
		ExpiresAt:          time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.True(t, wasReplayed)
	require.Equal(t, wonID, replayedRec.ExecutionID)
	require.Equal(t, []byte(`{"refundId":"rf_race_1"}`), replayedRec.OutputJSON)

	// Reusing the same Idempotency-Key with a different request_hash returns ErrExecutionIdempotencyConflict (409).
	_, _, err = repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID:        uuid.New(),
		PrincipalID:        racePrincipal,
		TokenID:            raceToken,
		ScopeFingerprint:   raceScope,
		Operation:          "acme-billing:createRefund",
		OperationKind:      ExecutionRequestKindService,
		OperationVersion:   "1.0.0",
		IdempotencyKeyHash: strPtr(raceKeyHash),
		RequestHash:        sha256Hex("different-payload"),
		ReadHandleHash:     sha256Hex("handle-conflict"),
		Status:             ExecutionRequestStatusRunning,
		ExpiresAt:          time.Now().UTC().Add(time.Hour),
	})
	require.ErrorIs(t, err, ErrExecutionIdempotencyConflict)

	// Guard check: Delete and ReleaseIdempotency must NOT mutate or delete a settled completed record.
	require.NoError(t, repoA.Delete(ctx, wonID))
	require.NoError(t, repoA.ReleaseIdempotency(ctx, wonID))
	stillPresent, err := repoB.GetForPrincipal(ctx, wonID, racePrincipal, raceScope, wonHandle)
	require.NoError(t, err)
	require.Equal(t, ExecutionRequestStatusCompleted, stillPresent.Status)
	require.NotNil(t, stillPresent.IdempotencyKeyHash)

	// GetForPrincipal rejects foreign principal, wrong scope, and wrong read_handle_hash uniformly.
	_, err = repoB.GetForPrincipal(ctx, wonID, uuid.New(), raceScope, wonHandle)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound)
	_, err = repoB.GetForPrincipal(ctx, wonID, racePrincipal, sha256Hex("wrong-scope"), wonHandle)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound)
	_, err = repoB.GetForPrincipal(ctx, wonID, racePrincipal, raceScope, sha256Hex("wrong-handle"))
	require.ErrorIs(t, err, ErrExecutionRequestNotFound)

	// 2. Cross-user isolation (cust_42 vs cust_99 under same PrincipalID) AND cross-bucket isolation (staging vs prod):
	//    both reserve independently with the exact same Idempotency-Key hash and cannot read each other's receipts.
	sharedPrincipal := uuid.New()
	sharedKeyHash := sha256Hex("shared-key-across-scopes")
	scopeCust42 := sha256Hex("bucket=staging|binding=cust_42")
	scopeCust99 := sha256Hex("bucket=staging|binding=cust_99")
	scopeProd := sha256Hex("bucket=prod|binding=cust_42")

	id42 := uuid.New()
	handle42 := sha256Hex("handle-cust-42")
	_, replayed, err := repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: id42, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "billing-ops:refundInvoice", OperationKind: ExecutionRequestKindApp,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(sharedKeyHash), RequestHash: sha256Hex("same-input"),
		ReadHandleHash: handle42, Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed)
	_, err = repoA.Complete(ctx, id42, ExecutionRequestTerminalState{Status: ExecutionRequestStatusCompleted, StatusCode: 200, OutputJSON: []byte(`{"user":"cust_42","env":"staging"}`)})
	require.NoError(t, err)

	id99 := uuid.New()
	handle99 := sha256Hex("handle-cust-99")
	_, replayed, err = repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: id99, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust99, Operation: "billing-ops:refundInvoice", OperationKind: ExecutionRequestKindApp,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(sharedKeyHash), RequestHash: sha256Hex("same-input"),
		ReadHandleHash: handle99, Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed, "cust_99 must not replay cust_42's receipt")
	_, err = repoB.Complete(ctx, id99, ExecutionRequestTerminalState{Status: ExecutionRequestStatusCompleted, StatusCode: 200, OutputJSON: []byte(`{"user":"cust_99","env":"staging"}`)})
	require.NoError(t, err)

	idProd := uuid.New()
	handleProd := sha256Hex("handle-prod")
	_, replayed, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: idProd, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeProd, Operation: "billing-ops:refundInvoice", OperationKind: ExecutionRequestKindApp,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(sharedKeyHash), RequestHash: sha256Hex("same-input"),
		ReadHandleHash: handleProd, Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed, "prod bucket must not replay staging bucket's receipt")
	_, err = repoA.Complete(ctx, idProd, ExecutionRequestTerminalState{Status: ExecutionRequestStatusCompleted, StatusCode: 200, OutputJSON: []byte(`{"user":"cust_42","env":"prod"}`)})
	require.NoError(t, err)

	// Cross-user and cross-bucket GetForPrincipal reads fail closed even with a stolen read handle.
	_, err = repoB.GetForPrincipal(ctx, id42, sharedPrincipal, scopeCust99, handle42)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound)
	_, err = repoB.GetForPrincipal(ctx, id42, sharedPrincipal, scopeProd, handle42)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound)
	got42, err := repoB.GetForPrincipal(ctx, id42, sharedPrincipal, scopeCust42, handle42)
	require.NoError(t, err)
	require.Equal(t, []byte(`{"user":"cust_42","env":"staging"}`), got42.OutputJSON)

	// 3. Pre-dispatch Delete and async ReleaseIdempotency release the idempotency slot cleanly.
	preDeleteID := uuid.New()
	preDeleteKey := sha256Hex("pre-dispatch-delete-key")
	_, replayed, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: preDeleteID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(preDeleteKey), RequestHash: sha256Hex("req-del"),
		ReadHandleHash: sha256Hex("h-del"), Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed)
	require.NoError(t, repoA.Delete(ctx, preDeleteID))
	// Key is immediately reusable after pre-dispatch Delete.
	_, replayed, err = repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: uuid.New(), PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(preDeleteKey), RequestHash: sha256Hex("req-del"),
		ReadHandleHash: sha256Hex("h-del-2"), Status: ExecutionRequestStatusQueued, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed)

	// Async pre-dispatch ReleaseIdempotency keeps the failed receipt inspectable while freeing the key for retry.
	asyncFailID := uuid.New()
	asyncKey := sha256Hex("async-release-key")
	asyncHandle := sha256Hex("async-release-handle")
	_, replayed, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: asyncFailID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(asyncKey), RequestHash: sha256Hex("req-async"),
		ReadHandleHash: asyncHandle, Status: ExecutionRequestStatusQueued, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed)
	require.NoError(t, repoA.MarkRunning(ctx, asyncFailID))
	require.NoError(t, repoA.ReleaseIdempotency(ctx, asyncFailID))
	_, err = repoA.Complete(ctx, asyncFailID, ExecutionRequestTerminalState{
		Status: ExecutionRequestStatusFailed, StatusCode: 409, ErrorCode: "bucket_required", ErrorMessage: "missing bucket",
	})
	require.NoError(t, err)
	// Original failed receipt stays readable via GetForPrincipal on Replica B.
	failedRec, err := repoB.GetForPrincipal(ctx, asyncFailID, sharedPrincipal, scopeCust42, asyncHandle)
	require.NoError(t, err)
	require.Equal(t, ExecutionRequestStatusFailed, failedRec.Status)
	require.Equal(t, "bucket_required", failedRec.ErrorCode)
	// Same Idempotency-Key can immediately reserve a brand-new execution.
	retryID := uuid.New()
	_, replayed, err = repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: retryID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(asyncKey), RequestHash: sha256Hex("req-async"),
		ReadHandleHash: sha256Hex("async-retry-handle"), Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, replayed)

	// 4. Indeterminate fence survival across CleanupExpired AND ReserveOrReplay, while expired completed/failed rows clean up!
	pastExpiry := time.Now().UTC().Add(-2 * time.Minute)
	expiredCompletedID := uuid.New()
	expiredCompletedKey := sha256Hex("expired-completed-key")
	_, _, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: expiredCompletedID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(expiredCompletedKey), RequestHash: sha256Hex("req-exp-comp"),
		ReadHandleHash: sha256Hex("h-exp-comp"), Status: ExecutionRequestStatusRunning, ExpiresAt: pastExpiry,
	})
	require.NoError(t, err)
	_, err = repoA.Complete(ctx, expiredCompletedID, ExecutionRequestTerminalState{Status: ExecutionRequestStatusCompleted, StatusCode: 200, OutputJSON: []byte(`{"old":true}`)})
	require.NoError(t, err)

	expiredFailedID := uuid.New()
	_, _, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: expiredFailedID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", RequestHash: sha256Hex("req-exp-fail"),
		ReadHandleHash: sha256Hex("h-exp-fail"), Status: ExecutionRequestStatusRunning, ExpiresAt: pastExpiry,
	})
	require.NoError(t, err)
	_, err = repoA.Complete(ctx, expiredFailedID, ExecutionRequestTerminalState{Status: ExecutionRequestStatusFailed, StatusCode: 502, ErrorCode: "upstream_http_error"})
	require.NoError(t, err)

	expiredRunningID := uuid.New()
	expiredRunningKey := sha256Hex("expired-running-key")
	_, _, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: expiredRunningID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(expiredRunningKey), RequestHash: sha256Hex("req-exp-run"),
		ReadHandleHash: sha256Hex("h-exp-run"), Status: ExecutionRequestStatusRunning, ExpiresAt: pastExpiry,
	})
	require.NoError(t, err)

	indeterminateID := uuid.New()
	indeterminateKey := sha256Hex("indeterminate-fence-key")
	indeterminateReqHash := sha256Hex("req-indet")
	_, _, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: indeterminateID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(indeterminateKey), RequestHash: indeterminateReqHash,
		ReadHandleHash: sha256Hex("h-indet"), Status: ExecutionRequestStatusRunning, ExpiresAt: pastExpiry,
	})
	require.NoError(t, err)
	_, err = repoA.Complete(ctx, indeterminateID, ExecutionRequestTerminalState{
		Status: ExecutionRequestStatusIndeterminate, StatusCode: 504, ErrorCode: "execution_interrupted",
	})
	require.NoError(t, err)

	// Delete must never delete an indeterminate fence.
	require.NoError(t, repoA.Delete(ctx, indeterminateID))
	// CleanupExpired deletes expired completed & failed rows ONLY; running and indeterminate fences survive unconditionally!
	cleaned, err := repoA.CleanupExpired(ctx, 100)
	require.NoError(t, err)
	require.GreaterOrEqual(t, cleaned, int64(2))

	_, err = repoB.Snapshot(ctx, expiredCompletedID)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound, "expired completed row should be deleted by CleanupExpired")
	_, err = repoB.Snapshot(ctx, expiredFailedID)
	require.ErrorIs(t, err, ErrExecutionRequestNotFound, "expired failed row should be deleted by CleanupExpired")

	survivingRunning, err := repoB.Snapshot(ctx, expiredRunningID)
	require.NoError(t, err, "active running row must survive CleanupExpired")
	require.Equal(t, ExecutionRequestStatusRunning, survivingRunning.Status)

	survivingIndet, err := repoB.Snapshot(ctx, indeterminateID)
	require.NoError(t, err, "indeterminate fence must survive CleanupExpired")
	require.Equal(t, ExecutionRequestStatusIndeterminate, survivingIndet.Status)

	// Attempting to reuse the indeterminate key fails closed with ErrExecutionIndeterminate even past expires_at!
	_, _, err = repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: uuid.New(), PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(indeterminateKey), RequestHash: indeterminateReqHash,
		ReadHandleHash: sha256Hex("h-indet-retry"), Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.ErrorIs(t, err, ErrExecutionIndeterminate)

	// Expired completed row (even if CleanupExpired hadn't run yet) is transparently replaced by ReserveOrReplay!
	expiredReplaceID := uuid.New()
	expiredReplaceKey := sha256Hex("expired-replace-key")
	_, _, err = repoA.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: expiredReplaceID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(expiredReplaceKey), RequestHash: sha256Hex("old-hash"),
		ReadHandleHash: sha256Hex("h-old"), Status: ExecutionRequestStatusRunning, ExpiresAt: pastExpiry,
	})
	require.NoError(t, err)
	_, err = repoA.Complete(ctx, expiredReplaceID, ExecutionRequestTerminalState{Status: ExecutionRequestStatusCompleted, StatusCode: 200})
	require.NoError(t, err)

	freshID := uuid.New()
	freshRec, wasReplayed, err := repoB.ReserveOrReplay(ctx, ExecutionRequestRecord{
		ExecutionID: freshID, PrincipalID: sharedPrincipal, TokenID: uuid.New(),
		ScopeFingerprint: scopeCust42, Operation: "acme-billing:createRefund", OperationKind: ExecutionRequestKindService,
		OperationVersion: "1.0.0", IdempotencyKeyHash: strPtr(expiredReplaceKey), RequestHash: sha256Hex("new-hash"),
		ReadHandleHash: sha256Hex("h-new"), Status: ExecutionRequestStatusRunning, ExpiresAt: time.Now().UTC().Add(time.Hour),
	})
	require.NoError(t, err)
	require.False(t, wasReplayed, "expired completed key must allow fresh replacement reservation")
	require.Equal(t, freshID, freshRec.ExecutionID)
}

// TestPostgresTriggerDeliveryStore verifies atomic cross-replica ReserveTriggerDelivery races
// across two independent store instances, ListActiveScheduleTriggers token/parent filtering,
// and ON DELETE CASCADE cleanup against live PostgreSQL.
func TestPostgresTriggerDeliveryStore(t *testing.T) {
	dbURL := os.Getenv("DATABASE_URL")
	// Skip live database assertions unless DATABASE_URL is configured.
	if dbURL == "" {
		t.Skip("Skipping Postgres trigger delivery store test: DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool, err := db.InitEnginePostgres(ctx, dbURL)
	require.NoError(t, err)
	defer pool.Close()

	require.NoError(t, db.InitBucketWebhookSchema(ctx, pool))
	require.NoError(t, db.InitExecutionRequestSchema(ctx, pool))

	storeA := NewPostgresStore(pool)
	storeB := NewCachedStore(NewPostgresStore(pool), nil)
	reqRepoA := storeA.(ExecutionRequestStore).ExecutionRequests()
	reqRepoB := storeB.(ExecutionRequestStore).ExecutionRequests()
	tokenRepo := storeA.(ExecutionTokenStore).ExecutionTokens()
	triggerRepo := storeA.(TriggerStore).Triggers()

	// Seed one bucket, an active root token, and a depth-1 substitute token granting billing-ops:reconcile.
	bucketID := uuid.New()
	_, err = pool.Exec(ctx, `INSERT INTO fused_buckets (id, name, is_default) VALUES ($1, $2, false)`, bucketID, "trig-deliv-"+bucketID.String()[:8])
	require.NoError(t, err)

	rootTok, err := tokenRepo.CreateRootToken(ctx, ExecutionTokenIssue{
		TokenHash: sha256Hex("root-tok-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "trigger-root",
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:reconcile"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
			CanDelegate:       true,
		},
	})
	require.NoError(t, err)

	subTok, err := tokenRepo.CreateSubstituteToken(ctx, ExecutionTokenIssue{
		TokenHash: sha256Hex("sub-tok-" + uuid.NewString()),
		Token: ExecutionToken{
			Name:              "trigger-sub",
			ParentTokenID:     &rootTok.ID,
			PrincipalID:       rootTok.PrincipalID,
			DefaultBucketID:   &bucketID,
			AllowedOperations: []string{"billing-ops:reconcile"},
			AllowedTransports: []string{"runtime"},
			BindingMode:       ExecutionTokenBindingDynamic,
		},
	})
	require.NoError(t, err)

	schedTrig, err := triggerRepo.CreateTrigger(ctx, Trigger{
		Name:             "sched-race-" + uuid.NewString()[:8],
		Kind:             TriggerKindSchedule,
		CronExpr:         "*/5 * * * *",
		AppSlug:          "billing-ops",
		EntryName:        "reconcile",
		ExecutionTokenID: subTok.ID,
		Enabled:          true,
	})
	require.NoError(t, err)

	// 1. 20-goroutine concurrent race across TWO store instances for one cron bucket key -> strictly 1 winner!
	deliveryKey := fmt.Sprintf("schedule:%s:%d", schedTrig.ID, time.Now().UTC().Truncate(time.Minute).Unix())
	startBarrier := make(chan struct{})
	var wins atomic.Int32
	var errs atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		target := reqRepoA
		// Split contenders across both independent store instances.
		if i%2 == 1 {
			target = reqRepoB
		}
		go func(repo ExecutionRequestRepository) {
			defer wg.Done()
			<-startBarrier
			claimed, reserveErr := repo.ReserveTriggerDelivery(ctx, schedTrig.ID, deliveryKey, uuid.New())
			// Track unexpected database failures separately from clean conflict losses.
			if reserveErr != nil {
				errs.Add(1)
				return
			}
			// Count only the single contender that inserted the primary key row.
			if claimed {
				wins.Add(1)
			}
		}(target)
	}
	close(startBarrier)
	wg.Wait()
	require.Equal(t, int32(0), errs.Load())
	require.Equal(t, int32(1), wins.Load(), "exactly 1 replica must win fused_trigger_deliveries reservation")

	// Missing trigger UUID maps FK violation to ErrTriggerNotFound.
	claimed, err := reqRepoA.ReserveTriggerDelivery(ctx, uuid.New(), "evt-missing-trigger", uuid.New())
	require.ErrorIs(t, err, ErrTriggerNotFound)
	require.False(t, claimed)

	// 2. ListActiveScheduleTriggers returns the active substitute schedule trigger, then hides it upon parent revocation!
	activeBefore, err := reqRepoA.ListActiveScheduleTriggers(ctx)
	require.NoError(t, err)
	foundBefore := false
	for _, item := range activeBefore {
		// Locate our newly created active schedule trigger in the returned list.
		if item.ID == schedTrig.ID {
			foundBefore = true
			break
		}
	}
	require.True(t, foundBefore, "active schedule trigger must appear before parent token revocation")

	// Revoke the root parent token; substitute child trigger must disappear from ListActiveScheduleTriggers immediately.
	_, err = tokenRepo.RevokeToken(ctx, rootTok.ID)
	require.NoError(t, err)
	activeAfter, err := reqRepoB.ListActiveScheduleTriggers(ctx)
	require.NoError(t, err)
	for _, item := range activeAfter {
		require.NotEqual(t, schedTrig.ID, item.ID, "schedule trigger bound to revoked parent lineage must not appear")
	}

	// 3. Deleting the trigger cascades deletion of its fused_trigger_deliveries rows cleanly.
	require.NoError(t, triggerRepo.DeleteTrigger(ctx, schedTrig.ID))
	var remaining int
	require.NoError(t, pool.QueryRow(ctx, `SELECT COUNT(*) FROM fused_trigger_deliveries WHERE trigger_id = $1`, schedTrig.ID).Scan(&remaining))
	require.Equal(t, 0, remaining, "ON DELETE CASCADE must remove delivery fences when trigger is deleted")
}
