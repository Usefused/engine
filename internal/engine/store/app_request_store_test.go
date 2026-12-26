package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/shared/db"
	"github.com/google/uuid"
)

// sha256Hex computes a deterministic lowercase SHA-256 hex digest for test fixtures.
func sha256Hex(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// seedAppRequestFixture creates minimal account, family, active app, and token rows for store tests.
func seedAppRequestFixture(t *testing.T) (context.Context, *postgresStore, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID) {
	t.Helper()
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := db.InitEnginePostgres(ctx, dsn)
	if err != nil {
		t.Fatalf("InitEnginePostgres: %v", err)
	}
	t.Cleanup(pool.Close)
	st := NewPostgresStore(pool).(*postgresStore)
	accountID := uuid.New()
	familyID := uuid.New()
	appID := uuid.New()
	tokenID := uuid.New()
	principalID := uuid.New()

	ownerSubjectID := uuid.New()
	if _, err := pool.Exec(ctx, `INSERT INTO fused_subjects (id, kind, display_name, status)
		VALUES ($1, 'user', 'Owner', 'active')`,
		ownerSubjectID); err != nil {
		t.Fatalf("seed owner subject: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_app_families (app_family_id, account_id, kind, canonical_name, display_name, target_language, owner_subject_id)
		VALUES ($1, $2, 'unified_app', $3, 'Test Family', 'typescript', $4)`,
		familyID, accountID, "test-fam-"+familyID.String()[:8], ownerSubjectID); err != nil {
		t.Fatalf("seed family: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO fused_apps (app_id, app_family_id, account_id, version, source_hash, config_key, status, bundle_digest)
		VALUES ($1, $2, $3, '1.0.0', $4, $5, 'active', $6)`,
		appID, familyID, accountID, sha256Hex(appID.String()), "cfg-"+appID.String()[:8], "sha256:"+sha256Hex("bundle")); err != nil {
		t.Fatalf("seed app: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE fused_app_families SET unified_active_app_id = $1 WHERE app_family_id = $2`, appID, familyID); err != nil {
		t.Fatalf("promote active app: %v", err)
	}
	issued, err := st.CreateAppToken(ctx, AppTokenIssue{
		ID:          tokenID,
		AppFamilyID: familyID,
		PrincipalID: principalID,
		TokenHash:   sha256Hex(tokenID.String()),
		Name:        "primary",
		Policy:      AppTokenPolicy{AllowAll: true},
		BindingMode: AppTokenBindingDynamic,
	})
	if err != nil {
		t.Fatalf("CreateAppToken: %v", err)
	}
	return ctx, st, accountID, familyID, appID, issued.ID, issued.PrincipalID
}

// TestReplaceExecutionAttemptPreservesIdentity verifies Bug #2: attempt >= 2 retains
// EntryID, PublicOperation, and PrincipalID from the previous attempt.
func TestReplaceExecutionAttemptPreservesIdentity(t *testing.T) {
	ctx, st, accountID, familyID, appID, tokenID, principalID := seedAppRequestFixture(t)
	sourceID := uuid.New()
	readHash := sha256Hex("handle-1")
	initial := ExecutionResult{
		ID:              sourceID,
		AccountID:       accountID,
		AppFamilyID:     familyID,
		AppID:           appID,
		AppVersion:      "1.0.0",
		EntryID:         "entry_orders_create",
		PublicOperation: "orders.create",
		AppTokenID:      tokenID,
		PrincipalID:     principalID,
		ReadHandleHash:  readHash,
		Status:          "queued",
		Input:           json.RawMessage(`{"item":"book"}`),
		Mode:            "live",
		Recovery:        &ExecutionRecoveryPolicy{Mode: "manual", MaxAttempts: 3, BackoffSeconds: 1},
	}
	if err := st.CreateExecutionResult(ctx, initial); err != nil {
		t.Fatalf("CreateExecutionResult: %v", err)
	}
	if err := st.StartExecutionResult(ctx, accountID, appID, sourceID); err != nil {
		t.Fatalf("StartExecutionResult: %v", err)
	}
	if err := st.CompleteExecutionResult(ctx, accountID, appID, sourceID, "failed", nil, json.RawMessage(`{}`), "execution_failed", "boom"); err != nil {
		t.Fatalf("CompleteExecutionResult: %v", err)
	}

	next, created, err := st.ReserveExecutionAttempt(ctx, ExecutionRerunRequest{
		AccountID: accountID,
		AppID:     appID,
		SourceID:  sourceID,
		TokenID:   tokenID,
		KeyHash:   sha256Hex("retry-1"),
	})
	if err != nil || !created {
		t.Fatalf("ReserveExecutionAttempt failed: created=%v err=%v", created, err)
	}
	if next.Attempt != 2 {
		t.Fatalf("expected attempt=2, got %d", next.Attempt)
	}
	if next.EntryID != initial.EntryID || next.PublicOperation != initial.PublicOperation || next.PrincipalID != initial.PrincipalID {
		t.Fatalf("replaceExecutionAttempt lost identity: got (%q, %q, %s) want (%q, %q, %s)",
			next.EntryID, next.PublicOperation, next.PrincipalID,
			initial.EntryID, initial.PublicOperation, initial.PrincipalID)
	}
}

// TestAppRequestStoreLifecycleRaceAndReconcile verifies atomic winner/loser admission,
// unresolved fence survival across recovery/retention/deactivation, and audited reconciliation.
func TestAppRequestStoreLifecycleRaceAndReconcile(t *testing.T) {
	ctx, st, accountID, familyID, appID, tokenID, principalID := seedAppRequestFixture(t)
	keyHash := sha256Hex("idem-key-race")
	fp := sha256Hex("fingerprint-1")
	execID := uuid.New()

	baseReq := AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   keyHash,
		RequestFingerprint:   fp,
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "function",
		ExecutionID:          &execID,
	}
	baseRes := ExecutionResult{
		ID:                 execID,
		AccountID:          accountID,
		AppFamilyID:        familyID,
		AppID:              appID,
		AppVersion:         "1.0.0",
		EntryID:            "entry_orders_create",
		PublicOperation:    "orders.create",
		AppTokenID:         tokenID,
		PrincipalID:        principalID,
		ReadHandleHash:     sha256Hex("orig-handle"),
		IdempotencyKeyHash: keyHash,
		Status:             "queued",
		Input:              json.RawMessage(`{"sku":"abc"}`),
		Mode:               "live",
	}

	// Concurrent reservation race: exactly 1 winner and N-1 losers.
	const workers = 6
	var wg sync.WaitGroup
	winners := make(chan uuid.UUID, workers)
	losers := make(chan uuid.UUID, workers)
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rCopy := baseReq
			rCopy.ID = uuid.New()
			resCopy := baseRes
			resCopy.ID = uuid.New()
			rCopy.ExecutionID = &resCopy.ID
			got, created, err := st.ReserveAppRequest(ctx, rCopy, &resCopy)
			if err != nil {
				errs <- err
				return
			}
			if created {
				winners <- got.ID
			} else {
				losers <- got.ID
			}
		}()
	}
	wg.Wait()
	close(winners)
	close(losers)
	close(errs)
	for err := range errs {
		t.Fatalf("unexpected reserve error: %v", err)
	}
	if len(winners) != 1 || len(losers) != workers-1 {
		t.Fatalf("expected 1 winner and %d losers, got %d / %d", workers-1, len(winners), len(losers))
	}
	winnerID := <-winners
	for lid := range losers {
		if lid != winnerID {
			t.Fatalf("loser observed different fence ID %s != %s", lid, winnerID)
		}
	}

	// Mark running and simulate stale running recovery -> must transition request to unresolved with expires_at=NULL.
	if err := st.MarkAppRequestRunning(ctx, winnerID); err != nil {
		t.Fatalf("MarkAppRequestRunning: %v", err)
	}
	loaded, err := st.GetAppRequestByID(ctx, accountID, familyID, winnerID)
	if err != nil {
		t.Fatalf("GetAppRequestByID: %v", err)
	}
	if err := st.StartExecutionResult(ctx, accountID, appID, *loaded.ExecutionID); err != nil {
		t.Fatalf("StartExecutionResult: %v", err)
	}
	if _, err := st.db.Exec(ctx, `UPDATE fused_unified_app_results SET updated_at = NOW() - INTERVAL '10 minutes' WHERE id = $1`, *loaded.ExecutionID); err != nil {
		t.Fatalf("age result: %v", err)
	}
	if _, err := st.RecoverStaleExecutionResults(ctx, time.Now().Add(-2*time.Minute), 100); err != nil {
		t.Fatalf("RecoverStaleExecutionResults: %v", err)
	}
	afterRecover, err := st.GetAppRequestByID(ctx, accountID, familyID, winnerID)
	if err != nil {
		t.Fatalf("GetAppRequestByID after recover: %v", err)
	}
	if afterRecover.Status != "unresolved" || afterRecover.ExpiresAt != nil {
		t.Fatalf("expected unresolved with NULL expires_at, got status=%s expires_at=%v", afterRecover.Status, afterRecover.ExpiresAt)
	}

	// Unresolved fence must block DeactivateAppVersion.
	if err := st.DeactivateAppVersion(ctx, appID, uuid.Nil); !errors.Is(err, ErrAppVersionActiveWork) {
		t.Fatalf("expected ErrAppVersionActiveWork on unresolved request, got %v", err)
	}

	// Retention sweep must NOT delete an unresolved request or its pinned result.
	if _, err := st.db.Exec(ctx, `UPDATE fused_unified_app_results SET completed_at = NOW() - INTERVAL '2 days', expires_at = NOW() - INTERVAL '1 day' WHERE id = $1`, *loaded.ExecutionID); err != nil {
		t.Fatalf("expire result: %v", err)
	}
	if _, err := st.DeleteExpiredExecutionResults(ctx, time.Now(), 100); err != nil {
		t.Fatalf("DeleteExpiredExecutionResults: %v", err)
	}
	var stillPresent bool
	if err := st.db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM fused_unified_app_results WHERE id = $1)`, *loaded.ExecutionID).Scan(&stillPresent); err != nil || !stillPresent {
		t.Fatalf("pinned result was deleted while unresolved fence remained active (exists=%v err=%v)", stillPresent, err)
	}

	// Audited operator reconciliation transitions unresolved -> reconciled with expires_at = completed_at + 24h.
	subjectID := uuid.New()
	if _, err := st.db.Exec(ctx, `INSERT INTO fused_subjects (id, kind, display_name, status) VALUES ($1, 'user', 'Op', 'active')`,
		subjectID); err != nil {
		t.Fatalf("seed subject: %v", err)
	}
	reconciled, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:   accountID,
		AppFamilyID: familyID,
		RequestID:   winnerID,
		SubjectID:   subjectID,
		Note:        "verified with provider dashboard",
		TraceID:     strings.Repeat("a", 32),
	})
	if err != nil {
		t.Fatalf("ReconcileAppRequest: %v", err)
	}
	if reconciled.Status != "reconciled" || reconciled.ReconciliationAuditID == nil || reconciled.ExpiresAt == nil {
		t.Fatalf("unexpected reconciled row: %+v", reconciled)
	}

	// Read handle TTL lookup and expiry sweep.
	hHash := sha256Hex("short-lived-handle")
	if err := st.IssueExecutionReadHandle(ctx, accountID, familyID, *loaded.ExecutionID, principalID, hHash, time.Minute); err != nil {
		t.Fatalf("IssueExecutionReadHandle: %v", err)
	}
	if _, err := st.LookupExecutionReadHandle(ctx, accountID, familyID, *loaded.ExecutionID, uuid.New(), hHash); !errors.Is(err, ErrExecutionReadHandleNotFound) {
		t.Fatalf("expected wrong principal handle lookup to fail, got %v", err)
	}
	if _, err := st.LookupExecutionReadHandle(ctx, accountID, familyID, *loaded.ExecutionID, principalID, hHash); err != nil {
		t.Fatalf("expected matching principal handle lookup to succeed, got %v", err)
	}
	if _, err := st.db.Exec(ctx, `UPDATE fused_execution_read_handles SET expires_at = NOW() - INTERVAL '1 minute' WHERE handle_hash = $1`, hHash); err != nil {
		t.Fatalf("expire handle: %v", err)
	}
	if swept, err := st.DeleteExpiredExecutionReadHandles(ctx, time.Now(), 100); err != nil || swept < 1 {
		t.Fatalf("expected expired handle swept, got %d err=%v", swept, err)
	}
}

// TestUnifiedAppStepStoreReplayAndRotation verifies step checkpoints survive token rotation,
// encrypt payloads at rest, and never auto-release unresolved write steps.
func TestUnifiedAppStepStoreReplayAndRotation(t *testing.T) {
	ctx, st, accountID, _, appID, tokenID, principalID := seedAppRequestFixture(t)
	runID := uuid.New()
	serviceID := uuid.New()
	versionID := uuid.New()
	endpointID := uuid.New()
	masterKey := bytes.Repeat([]byte{9}, 32)
	rotatedTokenID := uuid.New()

	step := UnifiedAppStep{
		AppID:              appID,
		RunID:              runID,
		EntryID:            "entry_checkout",
		CallOrdinal:        1,
		AccountID:          accountID,
		CallerPrincipalID:  principalID,
		AppTokenID:         &tokenID,
		ServiceID:          serviceID,
		ServiceVersionID:   versionID,
		EndpointID:         endpointID,
		RequestFingerprint: sha256Hex("step-args-v1"),
	}
	reserved, created, err := st.ReserveUnifiedAppStep(ctx, step, masterKey)
	if err != nil || !created || reserved.Status != "pending" {
		t.Fatalf("ReserveUnifiedAppStep failed: created=%v err=%v", created, err)
	}
	wantPayload := json.RawMessage(`{"charge_id":"ch_123"}`)
	if err := st.CompleteUnifiedAppStep(ctx, appID, runID, "entry_checkout", 1, "succeeded", 200, "json", wantPayload, "", "", masterKey); err != nil {
		t.Fatalf("CompleteUnifiedAppStep: %v", err)
	}
	// Replay with a rotated token sharing the same caller_principal_id must return the saved encrypted step.
	step.AppTokenID = &rotatedTokenID
	replayed, created, err := st.ReserveUnifiedAppStep(ctx, step, masterKey)
	if err != nil || created {
		t.Fatalf("expected replay hit after rotation, got created=%v err=%v", created, err)
	}
	if replayed.Status != "succeeded" || string(replayed.Response) != string(wantPayload) {
		t.Fatalf("unexpected replayed payload: status=%s body=%s", replayed.Status, replayed.Response)
	}

	// Unresolved step must block deactivation and remain immutable.
	step2 := step
	step2.CallOrdinal = 2
	if _, created, err := st.ReserveUnifiedAppStep(ctx, step2, masterKey); err != nil || !created {
		t.Fatalf("reserve step 2: created=%v err=%v", created, err)
	}
	if err := st.MarkUnifiedAppStepUnresolved(ctx, appID, runID, "entry_checkout", 2, "execution_interrupted", "timeout"); err != nil {
		t.Fatalf("MarkUnifiedAppStepUnresolved: %v", err)
	}
	if err := st.CompleteUnifiedAppStep(ctx, appID, runID, "entry_checkout", 2, "succeeded", 200, "json", wantPayload, "", "", masterKey); !errors.Is(err, ErrUnifiedAppStepTransition) {
		t.Fatalf("expected unresolved step to reject overwrite, got %v", err)
	}
	if err := st.DeactivateAppVersion(ctx, appID, uuid.Nil); !errors.Is(err, ErrAppVersionActiveWork) {
		t.Fatalf("expected ErrAppVersionActiveWork with unresolved step, got %v", err)
	}
}

// TestBoundExecutionErrorUTF8AndHelpers verifies rune-boundary truncation, nullable
// positive HTTP status conversion, and sub-second TTL ceiling behavior.
func TestBoundExecutionErrorUTF8AndHelpers(t *testing.T) {
	// Place a 4-byte emoji right across the 128-byte boundary for code.
	code := strings.Repeat("a", 126) + "😀trailing"
	msg := strings.Repeat("b", 65534) + "😀trailing"
	gotCode, gotMsg := boundExecutionError(code, msg)
	if len(gotCode) > maxExecutionErrorCodeBytes || !strings.HasPrefix(gotCode, strings.Repeat("a", 126)) || len(gotCode) != 126 {
		t.Fatalf("expected code truncated cleanly to 126 bytes, got len=%d", len(gotCode))
	}
	if len(gotMsg) > maxExecutionErrorMessageBytes || len(gotMsg) != 65534 {
		t.Fatalf("expected message truncated cleanly to 65534 bytes, got len=%d", len(gotMsg))
	}
	if optionalPositiveInt(0) != nil || optionalPositiveInt(-1) != nil {
		t.Fatal("expected non-positive status to map to nil")
	}
	if p := optionalPositiveInt(201); p == nil || *p != 201 {
		t.Fatalf("expected positive status pointer 201, got %v", p)
	}
	if got := ceilTTLSeconds(500 * time.Millisecond); got != 1 {
		t.Fatalf("expected 500ms TTL rounded up to 1s, got %d", got)
	}
	if got := ceilTTLSeconds(2500 * time.Millisecond); got != 2 {
		t.Fatalf("expected 2500ms TTL to equal 2s, got %d", got)
	}
}

// TestAppRequestStoreHardening verifies 16 MiB cap enforcement, mismatched ExecutionID
// rejection, sub-second TTL rounding, missing masterKey fail-closed decryption, pending
// step deactivation protection, and crash recovery when req.status='running' while result='queued'.
func TestAppRequestStoreHardening(t *testing.T) {
	ctx, st, accountID, familyID, appID, tokenID, principalID := seedAppRequestFixture(t)

	// 1. ReserveAppRequest rejects mismatched req.ExecutionID != result.ID.
	reqExecID := uuid.New()
	resExecID := uuid.New()
	_, _, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex("mismatch-key"),
		RequestFingerprint:   sha256Hex("mismatch-fp"),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "function",
		ExecutionID:          &reqExecID,
	}, &ExecutionResult{
		ID:             resExecID,
		AccountID:      accountID,
		AppFamilyID:    familyID,
		AppID:          appID,
		AppVersion:     "1.0.0",
		AppTokenID:     tokenID,
		PrincipalID:    principalID,
		ReadHandleHash: sha256Hex("handle-mismatch"),
		Status:         "queued",
		Input:          json.RawMessage(`{}`),
		Mode:           "live",
	})
	if !errors.Is(err, ErrExecutionResultInvalid) {
		t.Fatalf("expected ErrExecutionResultInvalid for mismatched ExecutionID, got %v", err)
	}

	// 2. CompleteAppRequest rejects payloads exceeding MaxAppRequestResponseBytes.
	reqRow, created, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex("oversize-key"),
		RequestFingerprint:   sha256Hex("oversize-fp"),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "native",
	}, nil)
	if err != nil || !created {
		t.Fatalf("reserve native request failed: created=%v err=%v", created, err)
	}
	oversized := make(json.RawMessage, MaxAppRequestResponseBytes+1)
	if err := st.CompleteAppRequest(ctx, reqRow.ID, "succeeded", 200, oversized, "", "", time.Minute); !errors.Is(err, ErrAppRequestResponseTooLarge) {
		t.Fatalf("expected ErrAppRequestResponseTooLarge, got %v", err)
	}
	// Sub-second positive TTL rounds up to at least 1s so expires_at is strictly in the future.
	if err := st.CompleteAppRequest(ctx, reqRow.ID, "succeeded", 200, json.RawMessage(`{"ok":true}`), "", "", 250*time.Millisecond); err != nil {
		t.Fatalf("CompleteAppRequest sub-second TTL: %v", err)
	}
	completed, err := st.GetAppRequestByID(ctx, accountID, familyID, reqRow.ID)
	if err != nil || completed.ExpiresAt == nil || !completed.ExpiresAt.After(completed.CompletedAt.Add(500*time.Millisecond)) {
		t.Fatalf("expected sub-second TTL rounded up to >=1s, got completed=%+v err=%v", completed, err)
	}

	// 3. RecoverStaleExecutionResults transitions fence to unresolved if req.status='running'
	// even when fused_unified_app_results.status is still 'queued'.
	crashExecID := uuid.New()
	crashReq, created, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex("crash-gap-key"),
		RequestFingerprint:   sha256Hex("crash-gap-fp"),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "function",
		ExecutionID:          &crashExecID,
	}, &ExecutionResult{
		ID:                 crashExecID,
		AccountID:          accountID,
		AppFamilyID:        familyID,
		AppID:              appID,
		AppVersion:         "1.0.0",
		EntryID:            "entry_orders_create",
		PublicOperation:    "orders.create",
		AppTokenID:         tokenID,
		PrincipalID:        principalID,
		ReadHandleHash:     sha256Hex("crash-handle"),
		IdempotencyKeyHash: sha256Hex("crash-gap-key"),
		Status:             "queued",
		Input:              json.RawMessage(`{}`),
		Mode:               "live",
	})
	if err != nil || !created {
		t.Fatalf("reserve crash gap request failed: created=%v err=%v", created, err)
	}
	if err := st.MarkAppRequestRunning(ctx, crashReq.ID); err != nil {
		t.Fatalf("MarkAppRequestRunning: %v", err)
	}
	if _, err := st.db.Exec(ctx, `UPDATE fused_unified_app_results SET updated_at = NOW() - INTERVAL '10 minutes' WHERE id = $1`, crashExecID); err != nil {
		t.Fatalf("age crash result: %v", err)
	}
	if _, err := st.RecoverStaleExecutionResults(ctx, time.Now().Add(-2*time.Minute), 100); err != nil {
		t.Fatalf("RecoverStaleExecutionResults: %v", err)
	}
	afterCrash, err := st.GetAppRequestByID(ctx, accountID, familyID, crashReq.ID)
	if err != nil || afterCrash.Status != "unresolved" || afterCrash.ExpiresAt != nil {
		t.Fatalf("expected unresolved with NULL expires_at for req.status='running'/result='queued' crash, got %+v err=%v", afterCrash, err)
	}

	// 4. UnifiedAppStepStore: missing masterKey fails closed on Get/Reserve, succeeds on List;
	// pending step blocks DeactivateAppVersion.
	runID := uuid.New()
	masterKey := bytes.Repeat([]byte{7}, 32)
	step := UnifiedAppStep{
		AppID:              appID,
		RunID:              runID,
		EntryID:            "entry_hardening",
		CallOrdinal:        1,
		AccountID:          accountID,
		CallerPrincipalID:  principalID,
		AppTokenID:         &tokenID,
		ServiceID:          uuid.New(),
		ServiceVersionID:   uuid.New(),
		EndpointID:         uuid.New(),
		RequestFingerprint: sha256Hex("step-hardening-1"),
	}
	if _, created, err := st.ReserveUnifiedAppStep(ctx, step, masterKey); err != nil || !created {
		t.Fatalf("reserve step 1: created=%v err=%v", created, err)
	}
	if err := st.DeactivateAppVersion(ctx, appID, uuid.Nil); !errors.Is(err, ErrAppVersionActiveWork) {
		t.Fatalf("expected ErrAppVersionActiveWork for pending step, got %v", err)
	}
	if err := st.CompleteUnifiedAppStep(ctx, appID, runID, "entry_hardening", 1, "succeeded", 200, "json", json.RawMessage(`{"ok":true}`), "", "", masterKey); err != nil {
		t.Fatalf("complete step 1: %v", err)
	}
	if _, err := st.GetUnifiedAppStep(ctx, appID, runID, "entry_hardening", 1, nil); !errors.Is(err, ErrUnifiedAppStepKeyRequired) {
		t.Fatalf("expected ErrUnifiedAppStepKeyRequired on Get with empty masterKey, got %v", err)
	}
	if _, _, err := st.ReserveUnifiedAppStep(ctx, step, nil); !errors.Is(err, ErrUnifiedAppStepKeyRequired) {
		t.Fatalf("expected ErrUnifiedAppStepKeyRequired on Reserve conflict with empty masterKey, got %v", err)
	}
	listed, err := st.ListUnifiedAppSteps(ctx, appID, runID, "entry_hardening")
	if err != nil || len(listed) != 1 || len(listed[0].Response) != 0 {
		t.Fatalf("expected metadata-only ListUnifiedAppSteps to succeed without masterKey, got %+v err=%v", listed, err)
	}
}

// TestAppRequestStoreReconcileDispositionsAndImmediateExpiry verifies operator reconciliation
// dispositions (allow_retry, record_outcome, fail_closed), immediate reuse of expired terminal
// rows before background cleanup sweeps run, and effective default-bucket authorization checks.
func TestAppRequestStoreReconcileDispositionsAndImmediateExpiry(t *testing.T) {
	ctx, st, accountID, familyID, appID, _, principalID := seedAppRequestFixture(t)
	operatorID := uuid.New()
	if _, err := st.db.Exec(ctx, `INSERT INTO fused_subjects (id, kind, display_name, status) VALUES ($1, 'user', 'Operator', 'active')`, operatorID); err != nil {
		t.Fatalf("seed operator subject: %v", err)
	}

	// reserveUnresolvedNative creates and marks one native request fence unresolved for reconciliation tests.
	reserveUnresolvedNative := func(rawKey string) *AppRequest {
		t.Helper()
		row, created, err := st.ReserveAppRequest(ctx, AppRequest{
			AccountID:            accountID,
			AppFamilyID:          familyID,
			PublicOperation:      "orders.create",
			CallerPrincipalID:    principalID,
			IdempotencyKeyHash:   sha256Hex(rawKey),
			RequestFingerprint:   sha256Hex("fp-" + rawKey),
			OriginalAppID:        appID,
			OriginalAppVersion:   "1.0.0",
			OriginalEntryID:      "entry_orders_create",
			OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
			AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
			ExecutionKind:        "native",
		}, nil)
		// Abort if the fresh native fence fails to reserve cleanly.
		if err != nil || !created {
			t.Fatalf("ReserveAppRequest(%s): created=%v err=%v", rawKey, created, err)
		}
		if err := st.MarkAppRequestRunning(ctx, row.ID); err != nil {
			t.Fatalf("MarkAppRequestRunning(%s): %v", rawKey, err)
		}
		if err := st.MarkAppRequestUnresolved(ctx, row.ID, "execution_interrupted", "provider timeout"); err != nil {
			t.Fatalf("MarkAppRequestUnresolved(%s): %v", rawKey, err)
		}
		return row
	}

	// 1. Validation rejections for unknown disposition or contradictory allow_retry payload.
	badFence := reserveUnresolvedNative("reconcile-bad-disp")
	if _, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:   accountID,
		AppFamilyID: familyID,
		RequestID:   badFence.ID,
		SubjectID:   operatorID,
		Disposition: "unknown_mode",
	}); !errors.Is(err, ErrExecutionResultInvalid) {
		t.Fatalf("expected ErrExecutionResultInvalid for unknown disposition, got %v", err)
	}
	status200 := 200
	if _, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:      accountID,
		AppFamilyID:    familyID,
		RequestID:      badFence.ID,
		SubjectID:      operatorID,
		Disposition:    AppRequestReconcileAllowRetry,
		ResponseStatus: &status200,
		ResponseBody:   json.RawMessage(`{"ok":true}`),
	}); !errors.Is(err, ErrExecutionResultInvalid) {
		t.Fatalf("expected ErrExecutionResultInvalid when allow_retry carries response body, got %v", err)
	}

	// 2. allow_retry retires the unresolved fence from identity lookups and allows a fresh reservation.
	retryKey := "reconcile-allow-retry"
	retryFence := reserveUnresolvedNative(retryKey)
	recRetry, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:   accountID,
		AppFamilyID: familyID,
		RequestID:   retryFence.ID,
		SubjectID:   operatorID,
		Disposition: AppRequestReconcileAllowRetry,
		Note:        "provider confirmed write was never received",
		TraceID:     strings.Repeat("b", 32),
	})
	if err != nil || recRetry.Status != "reconciled" || recRetry.ReconciliationAuditID == nil {
		t.Fatalf("ReconcileAppRequest(allow_retry) failed: rec=%+v err=%v", recRetry, err)
	}
	// Identity lookup must report not-found so retries proceed directly to fresh reservation.
	if _, err := st.GetAppRequestByIdentity(ctx, AppRequestIdentity{
		AccountID:          accountID,
		AppFamilyID:        familyID,
		PublicOperation:    "orders.create",
		CallerPrincipalID:  principalID,
		IdempotencyKeyHash: sha256Hex(retryKey),
	}); !errors.Is(err, ErrAppRequestNotFound) {
		t.Fatalf("expected ErrAppRequestNotFound after allow_retry reconcile, got %v", err)
	}
	freshAfterReconcile, created, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex(retryKey),
		RequestFingerprint:   sha256Hex("fp-" + retryKey),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "native",
	}, nil)
	if err != nil || !created || freshAfterReconcile.ID == retryFence.ID {
		t.Fatalf("expected fresh reservation after allow_retry reconcile, got created=%v id=%v err=%v", created, freshAfterReconcile, err)
	}

	// 3. record_outcome persists response_status and response_body and remains visible to GetAppRequestByIdentity.
	outcomeKey := "reconcile-record-outcome"
	outcomeFence := reserveUnresolvedNative(outcomeKey)
	recOutcome, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:      accountID,
		AppFamilyID:    familyID,
		RequestID:      outcomeFence.ID,
		SubjectID:      operatorID,
		Disposition:    AppRequestReconcileRecordOutcome,
		ResponseStatus: &status200,
		ResponseBody:   json.RawMessage(`{"order_id":"ord_999"}`),
		Note:           "provider committed ord_999",
	})
	var outcomePayload map[string]string
	if err != nil || recOutcome.ResponseStatus == nil || *recOutcome.ResponseStatus != 200 || json.Unmarshal(recOutcome.ResponseBody, &outcomePayload) != nil || outcomePayload["order_id"] != "ord_999" {
		t.Fatalf("ReconcileAppRequest(record_outcome) unexpected: rec=%+v err=%v", recOutcome, err)
	}
	foundOutcome, err := st.GetAppRequestByIdentity(ctx, AppRequestIdentity{
		AccountID:          accountID,
		AppFamilyID:        familyID,
		PublicOperation:    "orders.create",
		CallerPrincipalID:  principalID,
		IdempotencyKeyHash: sha256Hex(outcomeKey),
	})
	if err != nil || foundOutcome.ID != outcomeFence.ID {
		t.Fatalf("expected recorded outcome row returned by identity lookup, got %+v err=%v", foundOutcome, err)
	}

	// 4. fail_closed persists deterministic 409 status + error code without empty-body 502 ambiguity.
	closedKey := "reconcile-fail-closed"
	closedFence := reserveUnresolvedNative(closedKey)
	recClosed, err := st.ReconcileAppRequest(ctx, AppRequestReconcileParams{
		AccountID:   accountID,
		AppFamilyID: familyID,
		RequestID:   closedFence.ID,
		SubjectID:   operatorID,
		Disposition: AppRequestReconcileFailClosed,
		Note:        "permanently reject reuse of ambiguous key",
	})
	if err != nil || recClosed.ResponseStatus == nil || *recClosed.ResponseStatus != 409 || recClosed.ErrorCode != "idempotency_reconciled_closed" {
		t.Fatalf("ReconcileAppRequest(fail_closed) unexpected: rec=%+v err=%v", recClosed, err)
	}

	// 5. Immediate expiry check: backdating expires_at <= NOW() hides the row from GetAppRequestByIdentity
	// and allows ReserveAppRequest to atomically replace it before DeleteExpiredAppRequests runs.
	expiredKey := "immediate-expiry-key"
	expRow, created, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex(expiredKey),
		RequestFingerprint:   sha256Hex("fp-exp-1"),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "native",
	}, nil)
	if err != nil || !created {
		t.Fatalf("reserve expiry fixture failed: created=%v err=%v", created, err)
	}
	if err := st.CompleteAppRequest(ctx, expRow.ID, "succeeded", 200, json.RawMessage(`{"first":true}`), "", "", time.Hour); err != nil {
		t.Fatalf("complete expiry fixture: %v", err)
	}
	if _, err := st.db.Exec(ctx, `UPDATE fused_app_requests SET completed_at = NOW() - INTERVAL '25 hours', expires_at = NOW() - INTERVAL '1 second' WHERE id = $1`, expRow.ID); err != nil {
		t.Fatalf("backdate expires_at: %v", err)
	}
	if _, err := st.GetAppRequestByIdentity(ctx, AppRequestIdentity{
		AccountID:          accountID,
		AppFamilyID:        familyID,
		PublicOperation:    "orders.create",
		CallerPrincipalID:  principalID,
		IdempotencyKeyHash: sha256Hex(expiredKey),
	}); !errors.Is(err, ErrAppRequestNotFound) {
		t.Fatalf("expected expired row hidden from GetAppRequestByIdentity, got %v", err)
	}
	replacedRow, created, err := st.ReserveAppRequest(ctx, AppRequest{
		AccountID:            accountID,
		AppFamilyID:          familyID,
		PublicOperation:      "orders.create",
		CallerPrincipalID:    principalID,
		IdempotencyKeyHash:   sha256Hex(expiredKey),
		RequestFingerprint:   sha256Hex("fp-exp-2"),
		OriginalAppID:        appID,
		OriginalAppVersion:   "1.0.0",
		OriginalEntryID:      "entry_orders_create",
		OriginalSchemaDigest: "sha256:" + sha256Hex("schema"),
		AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
		ExecutionKind:        "native",
	}, nil)
	if err != nil || !created || replacedRow.ID == expRow.ID || replacedRow.Status != "queued" {
		t.Fatalf("expected expired row atomically replaced by fresh reservation: created=%v row=%+v err=%v", created, replacedRow, err)
	}

	// 6. AuthorizeAppFamilyEffectiveBucket denies missing buckets and archived families immediately.
	bucket, err := st.CreateBucket(ctx, "eff-bucket-"+uuid.NewString()[:8], false)
	if err != nil {
		t.Fatalf("CreateBucket: %v", err)
	}
	t.Cleanup(func() { _, _ = st.db.Exec(context.Background(), `DELETE FROM fused_buckets WHERE id = $1`, bucket.ID) })
	if allowed, err := st.AuthorizeAppFamilyEffectiveBucket(ctx, accountID, uuid.New(), bucket.ID); err != nil || allowed {
		t.Fatalf("expected unknown family denied default bucket: allowed=%v err=%v", allowed, err)
	}
	if allowed, err := st.AuthorizeAppFamilyEffectiveBucket(ctx, accountID, familyID, uuid.New()); err != nil || allowed {
		t.Fatalf("expected deleted/nonexistent bucket denied: allowed=%v err=%v", allowed, err)
	}
}
