package store

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// TestRecoverStaleNativeAppRequests verifies that RecoverStaleExecutionResults transitions
// abandoned native request fences (execution_id IS NULL) in both queued and running states
// to status='unresolved' with expires_at=NULL while leaving fresh in-flight native fences untouched.
func TestRecoverStaleNativeAppRequests(t *testing.T) {
	ctx, st, accountID, familyID, appID, _, principalID := seedAppRequestFixture(t)
	cached := NewCachedStore(st, nil).(ExecutionResultRecoveryStore)

	// reserveNative creates one native request fence (execution_id IS NULL) for crash recovery testing.
	reserveNative := func(rawKey string, markRunning bool) *AppRequest {
		t.Helper()
		row, created, err := st.ReserveAppRequest(ctx, AppRequest{
			AccountID:            accountID,
			AppFamilyID:          familyID,
			PublicOperation:      "issues.create",
			CallerPrincipalID:    principalID,
			IdempotencyKeyHash:   sha256Hex(rawKey),
			RequestFingerprint:   sha256Hex("fp-" + rawKey),
			OriginalAppID:        appID,
			OriginalAppVersion:   "1.0.0",
			OriginalEntryID:      "entry_issues_create",
			OriginalSchemaDigest: "sha256:" + sha256Hex("native-schema"),
			AuthScopeJSON:        json.RawMessage(`{"allow_all":true}`),
			ExecutionKind:        "native",
		}, nil)
		// Abort if the test native fence cannot be inserted cleanly.
		if err != nil || !created {
			t.Fatalf("ReserveAppRequest(%s): created=%v err=%v", rawKey, created, err)
		}
		// Advance to running when simulating a crash after dispatch admission.
		if markRunning {
			if err := st.MarkAppRequestRunning(ctx, row.ID); err != nil {
				t.Fatalf("MarkAppRequestRunning(%s): %v", rawKey, err)
			}
		}
		return row
	}

	staleQueued := reserveNative("native-stale-queued-"+appID.String(), false)
	staleRunning := reserveNative("native-stale-running-"+appID.String(), true)
	freshRunning := reserveNative("native-fresh-running-"+appID.String(), true)
	t.Cleanup(func() {
		_, _ = st.db.Exec(context.Background(), `DELETE FROM fused_app_requests WHERE id IN ($1,$2,$3)`, staleQueued.ID, staleRunning.ID, freshRunning.ID)
	})

	if _, err := st.db.Exec(ctx, `UPDATE fused_app_requests SET updated_at = NOW() - INTERVAL '10 minutes' WHERE id IN ($1,$2)`, staleQueued.ID, staleRunning.ID); err != nil {
		t.Fatalf("age stale native fences: %v", err)
	}

	recovered, err := cached.RecoverStaleExecutionResults(ctx, time.Now().Add(-2*time.Minute), 500)
	// Require the sweep to succeed and account for at least both aged native rows.
	if err != nil || recovered < 2 {
		t.Fatalf("RecoverStaleExecutionResults: recovered=%d err=%v", recovered, err)
	}

	for _, id := range []struct {
		name string
		req  *AppRequest
	}{
		{"stale_queued", staleQueued},
		{"stale_running", staleRunning},
	} {
		got, readErr := st.GetAppRequestByID(ctx, accountID, familyID, id.req.ID)
		// Fail if the recovered fence row cannot be read back.
		if readErr != nil {
			t.Fatalf("GetAppRequestByID(%s): %v", id.name, readErr)
		}
		// Crashed native fences must become unresolved with expires_at=NULL so ambiguous writes never auto-retry.
		if got.Status != "unresolved" || got.ExpiresAt != nil || got.ErrorCode != "execution_interrupted" {
			t.Fatalf("%s expected status=unresolved expires_at=nil error_code=execution_interrupted, got %+v", id.name, got)
		}
	}

	freshGot, err := st.GetAppRequestByID(ctx, accountID, familyID, freshRunning.ID)
	// Confirm active non-stale native rows remain running during recovery sweeps.
	if err != nil || freshGot.Status != "running" {
		t.Fatalf("fresh native row unexpectedly modified: %+v err=%v", freshGot, err)
	}
}
