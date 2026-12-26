package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// stubExecutionAuthStore provides minimal FamilyExecutionResultStore + AppRequestStore behavior for unit tests.
type stubExecutionAuthStore struct {
	store.Store
	record            *store.ExecutionResult
	handle            *store.ExecutionReadHandle
	markRunningErr    error
	completeCalls     int
	lastCompleteState string
	lastCompleteCode  string
	lastCompleteBody  json.RawMessage
	appRequest        *store.AppRequest
	reconcileCalls    int
}

// GetFamilyExecutionResult returns the seeded execution record or ErrExecutionResultNotFound.
func (s *stubExecutionAuthStore) GetFamilyExecutionResult(_ context.Context, _, _, _ uuid.UUID) (*store.ExecutionResult, error) {
	// Return authoritative absence when no execution record was seeded.
	if s.record == nil {
		return nil, store.ErrExecutionResultNotFound
	}
	return s.record, nil
}

// ReserveAppRequest returns conflict by default because auth unit tests do not admit new fences.
func (s *stubExecutionAuthStore) ReserveAppRequest(context.Context, store.AppRequest, *store.ExecutionResult) (*store.AppRequest, bool, error) {
	return nil, false, store.ErrAppRequestConflict
}

// GetAppRequestByIdentity reports absence for stubbed lookups.
func (s *stubExecutionAuthStore) GetAppRequestByIdentity(context.Context, store.AppRequestIdentity) (*store.AppRequest, error) {
	return nil, store.ErrAppRequestNotFound
}

// GetAppRequestByID returns the seeded app request row when present.
func (s *stubExecutionAuthStore) GetAppRequestByID(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) (*store.AppRequest, error) {
	if s.appRequest != nil {
		return s.appRequest, nil
	}
	return nil, store.ErrAppRequestNotFound
}

// MarkAppRequestRunning returns the configured error to exercise fail-closed dispatch abort paths.
func (s *stubExecutionAuthStore) MarkAppRequestRunning(context.Context, uuid.UUID) error {
	return s.markRunningErr
}

// CompleteAppRequest captures terminal persistence arguments for test assertions.
func (s *stubExecutionAuthStore) CompleteAppRequest(_ context.Context, _ uuid.UUID, status string, _ int, body json.RawMessage, errCode, _ string, _ time.Duration) error {
	s.completeCalls++
	s.lastCompleteState = status
	s.lastCompleteCode = errCode
	s.lastCompleteBody = body
	return nil
}

// MarkAppRequestUnresolved is a no-op stub for unit tests.
func (s *stubExecutionAuthStore) MarkAppRequestUnresolved(context.Context, uuid.UUID, string, string) error {
	return nil
}

// ReconcileAppRequest records reconciliation attempts and returns a reconciled placeholder row.
func (s *stubExecutionAuthStore) ReconcileAppRequest(_ context.Context, params store.AppRequestReconcileParams) (*store.AppRequest, error) {
	s.reconcileCalls++
	return &store.AppRequest{ID: params.RequestID, AppFamilyID: params.AppFamilyID, Status: "reconciled"}, nil
}

// IssueExecutionReadHandle is a no-op stub for unit tests.
func (s *stubExecutionAuthStore) IssueExecutionReadHandle(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, uuid.UUID, string, time.Duration) error {
	return nil
}

// LookupExecutionReadHandle verifies exact ownership, digest, and expiry against the seeded handle.
func (s *stubExecutionAuthStore) LookupExecutionReadHandle(_ context.Context, accountID, familyID, execID, principalID uuid.UUID, hash string) (*store.ExecutionReadHandle, error) {
	// Reject any mismatch or expired handle identically to PostgreSQL.
	if s.handle == nil ||
		s.handle.AccountID != accountID ||
		s.handle.AppFamilyID != familyID ||
		s.handle.ExecutionID != execID ||
		s.handle.CallerPrincipalID != principalID ||
		s.handle.HandleHash != hash ||
		time.Now().After(s.handle.ExpiresAt) {
		return nil, store.ErrExecutionReadHandleNotFound
	}
	return s.handle, nil
}

// DeleteExpiredAppRequests is a no-op stub returning zero swept rows.
func (s *stubExecutionAuthStore) DeleteExpiredAppRequests(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// DeleteExpiredExecutionReadHandles is a no-op stub returning zero swept rows.
func (s *stubExecutionAuthStore) DeleteExpiredExecutionReadHandles(context.Context, time.Time, int) (int64, error) {
	return 0, nil
}

// stubStepStore is an in-memory UnifiedAppStepStore for testing ordinal replay and divergence detection.
type stubStepStore struct {
	steps map[int]*store.UnifiedAppStep
}

// ReserveUnifiedAppStep inserts a pending step or returns a copy of the existing checkpoint.
func (s *stubStepStore) ReserveUnifiedAppStep(_ context.Context, step store.UnifiedAppStep, _ []byte) (*store.UnifiedAppStep, bool, error) {
	// Return a copy so callers cannot mutate stored checkpoint state directly.
	if existing, ok := s.steps[step.CallOrdinal]; ok {
		cp := *existing
		return &cp, false, nil
	}
	step.Status = "pending"
	cp := step
	s.steps[step.CallOrdinal] = &cp
	return &cp, true, nil
}

// GetUnifiedAppStep fetches one seeded checkpoint by ordinal.
func (s *stubStepStore) GetUnifiedAppStep(_ context.Context, _, _ uuid.UUID, _ string, ordinal int, _ []byte) (*store.UnifiedAppStep, error) {
	if existing, ok := s.steps[ordinal]; ok {
		return existing, nil
	}
	return nil, store.ErrUnifiedAppStepNotFound
}

// CompleteUnifiedAppStep updates an existing in-memory checkpoint's terminal fields.
func (s *stubStepStore) CompleteUnifiedAppStep(_ context.Context, _, _ uuid.UUID, _ string, ordinal int, status string, _ int, _ string, resp json.RawMessage, errCode, errMsg string, _ []byte) error {
	if existing, ok := s.steps[ordinal]; ok {
		existing.Status = status
		existing.Response = resp
		existing.ErrorCode = errCode
		existing.ErrorMessage = errMsg
	}
	return nil
}

// MarkUnifiedAppStepUnresolved transitions an existing in-memory checkpoint to unresolved.
func (s *stubStepStore) MarkUnifiedAppStepUnresolved(_ context.Context, _, _ uuid.UUID, _ string, ordinal int, errCode, errMsg string) error {
	if existing, ok := s.steps[ordinal]; ok {
		existing.Status = "unresolved"
		existing.ErrorCode = errCode
		existing.ErrorMessage = errMsg
	}
	return nil
}

// ListUnifiedAppSteps is a no-op stub returning no rows.
func (s *stubStepStore) ListUnifiedAppSteps(context.Context, uuid.UUID, uuid.UUID, string) ([]store.UnifiedAppStep, error) {
	return nil, nil
}

// stubOversizeNativeRuntime returns a >16 MiB payload to test runWinningAppRequest fail-closed caps.
type stubOversizeNativeRuntime struct {
	calls int
}

// ConnectAppRuntime is a no-op stub.
func (r *stubOversizeNativeRuntime) ConnectAppRuntime(context.Context, uuid.UUID) error {
	return nil
}

// DisconnectAppRuntime is a no-op stub.
func (r *stubOversizeNativeRuntime) DisconnectAppRuntime(uuid.UUID) {}

// ResolvePhysicalOperationByName is unused by native exact-pin execution tests.
func (r *stubOversizeNativeRuntime) ResolvePhysicalOperationByName(context.Context, uuid.UUID, string) (sandbox.ResolvedPhysicalOperation, bool, error) {
	return sandbox.ResolvedPhysicalOperation{}, false, nil
}

// ResolveExactPhysicalOperations returns one placeholder operation matching the requested binding count.
func (r *stubOversizeNativeRuntime) ResolveExactPhysicalOperations(context.Context, uuid.UUID, []sandbox.ExactOperationBinding) ([]sandbox.ResolvedPhysicalOperation, error) {
	return []sandbox.ResolvedPhysicalOperation{{}}, nil
}

// ValidateResolvedPhysicalSelectors accepts all selectors for test dispatch.
func (r *stubOversizeNativeRuntime) ValidateResolvedPhysicalSelectors(sandbox.ResolvedPhysicalOperation, sandbox.PhysicalExecutionSelectors) error {
	return nil
}

// ExecuteResolvedPhysicalJSON counts calls and returns a JSON body larger than 16 MiB.
func (r *stubOversizeNativeRuntime) ExecuteResolvedPhysicalJSON(context.Context, auth.RuntimeIdentity, sandbox.ResolvedPhysicalOperation, sandbox.PhysicalExecutionRequest) (sandbox.PhysicalExecutionResult, error) {
	r.calls++
	big := `"` + strings.Repeat("x", store.MaxAppRequestResponseBytes+64) + `"`
	return sandbox.PhysicalExecutionResult{StatusCode: http.StatusOK, Body: []byte(big)}, nil
}

// testHandlePair produces a valid 64-hex handle and its SHA-256 digest.
func testHandlePair(seed string) (string, string) {
	raw := strings.Repeat(seed, 64)[:64]
	sum := sha256.Sum256([]byte(raw))
	return raw, hex.EncodeToString(sum[:])
}

// TestExecutionResultGetPrincipalAndHandleAuth verifies Bug #3: wrong principal,
// narrowed/revoked token operations, and expired handles are rejected.
func TestExecutionResultGetPrincipalAndHandleAuth(t *testing.T) {
	accountID := uuid.New()
	familyID := uuid.New()
	execID := uuid.New()
	ownerPrincipal := uuid.New()
	otherPrincipal := uuid.New()
	origRaw, origHash := testHandlePair("a")
	altRaw, altHash := testHandlePair("b")

	st := &stubExecutionAuthStore{
		record: &store.ExecutionResult{
			ID:              execID,
			AccountID:       accountID,
			AppFamilyID:     familyID,
			PrincipalID:     ownerPrincipal,
			PublicOperation: "orders.create",
			ReadHandleHash:  origHash,
			Status:          "succeeded",
		},
		handle: &store.ExecutionReadHandle{
			AccountID:         accountID,
			AppFamilyID:       familyID,
			ExecutionID:       execID,
			CallerPrincipalID: otherPrincipal,
			HandleHash:        altHash,
			ExpiresAt:         time.Now().Add(time.Minute),
		},
	}
	server := &EngineGRPCServer{store: st}
	scope := &store.AppRuntime{AccountID: accountID, AppFamilyID: familyID, Kind: store.AppKindUnifiedApp}
	ownerIdentity := auth.RuntimeIdentity{AccountID: accountID, AppFamilyID: familyID, PrincipalID: ownerPrincipal, TokenPolicy: store.AppTokenPolicy{AllowAll: true}}
	otherIdentity := auth.RuntimeIdentity{AccountID: accountID, AppFamilyID: familyID, PrincipalID: otherPrincipal, TokenPolicy: store.AppTokenPolicy{AllowAll: true}}
	narrowIdentity := auth.RuntimeIdentity{AccountID: accountID, AppFamilyID: familyID, PrincipalID: ownerPrincipal, TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"orders.list"}}}

	// makeReq builds an HTTP GET request carrying the provided execution read handle header.
	makeReq := func(h string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Header.Set("X-Execution-Read-Handle", h)
		return r
	}
	// Owner with original handle and allowAll succeeds.
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(origRaw), scope, ownerIdentity, familyID, execID); err != nil {
		t.Fatalf("expected owner read allowed, got %v", err)
	}
	// Different principal presenting original handle is denied 403.
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(origRaw), scope, otherIdentity, familyID, execID); err == nil || err.status != http.StatusForbidden {
		t.Fatalf("expected 403 for wrong principal, got %+v", err)
	}
	// Narrowed token omitting orders.create is denied 403.
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(origRaw), scope, narrowIdentity, familyID, execID); err == nil || err.status != http.StatusForbidden {
		t.Fatalf("expected 403 for narrowed token, got %+v", err)
	}
	// Secondary principal-bound handle succeeds while unexpired and fails 404 when expired.
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(altRaw), scope, otherIdentity, familyID, execID); err != nil {
		t.Fatalf("expected valid secondary handle allowed, got %v", err)
	}
	st.handle.ExpiresAt = time.Now().Add(-time.Second)
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(altRaw), scope, otherIdentity, familyID, execID); err == nil || err.status != http.StatusNotFound {
		t.Fatalf("expected 404 for expired handle, got %+v", err)
	}
	// Legacy nil-principal row stays readable under matching handle + operation grant.
	st.record.PrincipalID = uuid.Nil
	if _, err := server.authorizedEndpointExecutionResult(context.Background(), makeReq(origRaw), scope, otherIdentity, familyID, execID); err != nil {
		t.Fatalf("expected legacy nil-principal row allowed, got %v", err)
	}
}

// TestStepRecoveryPlanEligibilityAndWarnings verifies SOAP/SSE/pagination rejection
// for stepRecovery: true / snapshot: true and warning emission for stepRecovery: false.
func TestStepRecoveryPlanEligibilityAndWarnings(t *testing.T) {
	trueVal := true
	falseVal := false
	epSOAP := uuid.New().String()
	epSSE := uuid.New().String()
	epPag := uuid.New().String()
	services := []resolvedServiceContract{{
		Operations: []resolvedOperationContract{
			{EndpointID: epSOAP, Operation: "soapCall", Protocol: "soap", ProtocolMeta: map[string]any{"method": "SOAP"}},
			{EndpointID: epSSE, Operation: "streamCall", Protocol: "rest", ProtocolMeta: map[string]any{"method": "GET", "sse": true}},
			{EndpointID: epPag, Operation: "listCall", Protocol: "rest", ProtocolMeta: map[string]any{"method": "GET", "paginated": true}},
		},
	}}
	for _, tc := range []struct {
		name, epID string
	}{
		{"SOAP", epSOAP},
		{"SSE", epSSE},
		{"pagination", epPag},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			manifest := &UnifiedAppManifestV2{
				Operations: []ManifestV2OperationPin{{ID: "op1", Operation: tc.name, EndpointID: tc.epID}},
				Entries: []ManifestV2EntryDefinition{{
					ID:                 "fn1",
					Kind:               "function",
					StepRecovery:       &trueVal,
					DirectOperationIds: []string{"op1"},
				}},
			}
			if _, err := checkStepRecoveryEligibility(manifest, services); err == nil {
				t.Fatalf("expected %s to be rejected under stepRecovery: true", tc.name)
			}
		})
	}
	// Explicit stepRecovery: false emits a plan warning instead of failing.
	warnManifest := &UnifiedAppManifestV2{
		Operations: []ManifestV2OperationPin{{ID: "op1", Operation: "soapCall", EndpointID: epSOAP}},
		Entries: []ManifestV2EntryDefinition{{
			ID:                 "fn_norec",
			Kind:               "function",
			StepRecovery:       &falseVal,
			DirectOperationIds: []string{"op1"},
		}},
	}
	warnings, err := checkStepRecoveryEligibility(warnManifest, services)
	if err != nil {
		t.Fatalf("unexpected error for stepRecovery: false: %v", err)
	}
	if len(warnings) != 1 || warnings[0]["code"] != "step_recovery_disabled" {
		t.Fatalf("expected step_recovery_disabled warning, got %+v", warnings)
	}
}

// TestStepRecoveryDivergenceAndUnresolved verifies saved steps reject mismatched args
// with step_replay_diverged and block unresolved writes with idempotency_unresolved.
func TestStepRecoveryDivergenceAndUnresolved(t *testing.T) {
	stepStore := &stubStepStore{steps: make(map[int]*store.UnifiedAppStep)}
	binding := sandbox.ExactOperationBinding{
		ServiceID:        uuid.New(),
		ServiceVersionID: uuid.New(),
		EndpointID:       uuid.New(),
	}
	host := &executionCapabilityHost{
		identity:      auth.RuntimeIdentity{AccountID: uuid.New(), AppID: uuid.New(), PrincipalID: uuid.New()},
		snapshotRunID: uuid.New(),
		entryID:       "entry_1",
		stepStore:     stepStore,
	}
	origArgs := map[string]any{"order_id": "1"}
	fp, err := computeStepRequestFingerprint(binding, origArgs, sandbox.PhysicalExecutionSelectors{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Seed a succeeded step for ordinal 1 and an unresolved step for ordinal 2.
	stepStore.steps[1] = &store.UnifiedAppStep{
		CallOrdinal:        1,
		ServiceID:          binding.ServiceID,
		ServiceVersionID:   binding.ServiceVersionID,
		EndpointID:         binding.EndpointID,
		RequestFingerprint: fp,
		Status:             "succeeded",
		Response:           json.RawMessage(`{"ok":true}`),
	}
	// Matching args return saved response directly without touching host.runtime (which is nil!).
	got, err := host.executeCheckpointedWorkspaceOperation(context.Background(), 1, binding, capabilityHostFetchRequest{Input: origArgs}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
	if err != nil || string(got) != `{"ok":true}` {
		t.Fatalf("expected replayed response, got body=%s err=%v", got, err)
	}
	// Changed args trigger step_replay_diverged instead of calling provider.
	_, err = host.executeCheckpointedWorkspaceOperation(context.Background(), 1, binding, capabilityHostFetchRequest{Input: map[string]any{"order_id": "2"}}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
	if err == nil || !strings.Contains(err.Error(), "step_replay_diverged") {
		t.Fatalf("expected step_replay_diverged, got %v", err)
	}
	// Unresolved step returns idempotency_unresolved instead of repeating write.
	stepStore.steps[2] = &store.UnifiedAppStep{
		CallOrdinal:        2,
		ServiceID:          binding.ServiceID,
		ServiceVersionID:   binding.ServiceVersionID,
		EndpointID:         binding.EndpointID,
		RequestFingerprint: fp,
		Status:             "unresolved",
	}
	_, err = host.executeCheckpointedWorkspaceOperation(context.Background(), 2, binding, capabilityHostFetchRequest{Input: origArgs}, sandbox.PhysicalExecutionSelectors{}, nil, "", "")
	if err == nil || !strings.Contains(err.Error(), "idempotency_unresolved") {
		t.Fatalf("expected idempotency_unresolved, got %v", err)
	}
}

// TestAppRequestFingerprintNormalization verifies missing schema defaults normalize identically
// and expected_app_id is excluded from the request fingerprint.
func TestAppRequestFingerprintNormalization(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":     map[string]any{"type": "string"},
			"currency": map[string]any{"type": "string", "default": "USD"},
		},
	}
	appV1 := uuid.New()
	appV2 := uuid.New()
	fpA, err := computeAppRequestFingerprint("orders.create", restExecutionRequest{
		ExpectedAppID: &appV1,
		Input:         json.RawMessage(`{"name":"widget"}`),
	}, schema)
	if err != nil {
		t.Fatal(err)
	}
	fpB, err := computeAppRequestFingerprint("orders.create", restExecutionRequest{
		ExpectedAppID: &appV2,
		Input:         json.RawMessage(`{"currency":"USD","name":"widget"}`),
	}, schema)
	if err != nil {
		t.Fatal(err)
	}
	if fpA != fpB {
		t.Fatalf("equivalent requests with schema defaults and different expected_app_id should match: %s != %s", fpA, fpB)
	}
	// Different bucket must change the fingerprint.
	bucket := uuid.New()
	fpC, err := computeAppRequestFingerprint("orders.create", restExecutionRequest{
		BucketID: &bucket,
		Input:    json.RawMessage(`{"currency":"USD","name":"widget"}`),
	}, schema)
	if err != nil {
		t.Fatal(err)
	}
	if fpA == fpC {
		t.Fatal("different bucket_id must produce a different fingerprint")
	}
}

// TestAppRequestAuthScopeFailClosed verifies empty/malformed AuthScopeJSON, bucket
// mismatch, binding-mode mismatch, and unauthorized recorded scope all fail closed.
func TestAppRequestAuthScopeFailClosed(t *testing.T) {
	server := &EngineGRPCServer{store: &stubExecutionAuthStore{}}
	bucketA := uuid.New()
	ac := appRequestAdmissionContext{
		identity: auth.RuntimeIdentity{
			TokenPolicy: store.AppTokenPolicy{AllowAll: true},
			BindingMode: store.AppTokenBindingDynamic,
		},
	}
	for _, tc := range []struct {
		name      string
		raw       json.RawMessage
		reqBucket *uuid.UUID
		wantCode  int
	}{
		{"empty_scope", nil, nil, http.StatusServiceUnavailable},
		{"malformed_json", json.RawMessage(`{invalid`), nil, http.StatusServiceUnavailable},
		{"bucket_mismatch", json.RawMessage(`{"allow_all":true,"bucket_id":"` + bucketA.String() + `"}`), nil, http.StatusForbidden},
		{"binding_mode_mismatch", json.RawMessage(`{"allow_all":true,"binding_mode":"static"}`), nil, http.StatusForbidden},
		{"recorded_op_missing", json.RawMessage(`{"allow_all":false,"allowed_operations":["orders.list"]}`), nil, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acCopy := ac
			acCopy.decoded.BucketID = tc.reqBucket
			existing := &store.AppRequest{PublicOperation: "orders.create", AuthScopeJSON: tc.raw}
			_, err := server.checkAppRequestAuthScope(context.Background(), existing, acCopy)
			if err == nil || err.status != tc.wantCode {
				t.Fatalf("expected HTTP %d, got %+v", tc.wantCode, err)
			}
		})
	}
}

// TestRunWinningAppRequestMarkRunningFailureAbortsDispatch verifies a failed
// MarkAppRequestRunning transition aborts with 503 and never calls the provider.
func TestRunWinningAppRequestMarkRunningFailureAbortsDispatch(t *testing.T) {
	st := &stubExecutionAuthStore{markRunningErr: errors.New("db unavailable")}
	rt := &stubOversizeNativeRuntime{}
	server := &EngineGRPCServer{store: st, restRuntime: rt}
	_, runErr := server.runWinningAppRequest(context.Background(), st, &store.AppRequest{
		ID:            uuid.New(),
		ExecutionKind: "native",
	}, appRequestAdmissionContext{
		scope:         &store.AppRuntime{Version: "1.0.0"},
		identity:      auth.RuntimeIdentity{AppID: uuid.New(), AppFamilyID: uuid.New()},
		resolvedEntry: &resolvedUnifiedAppEntry{EntryID: "e1", PublicPath: "orders.create", EntryKind: "native"},
	}, nil, "")
	if runErr == nil || runErr.status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when MarkAppRequestRunning fails, got %+v", runErr)
	}
	if rt.calls != 0 {
		t.Fatalf("provider must not be dispatched when MarkAppRequestRunning fails, got %d calls", rt.calls)
	}
}

// TestRunWinningAppRequestOversizedResponseFailClosed verifies a native response
// exceeding 16 MiB persists failed/response_too_large with nil body and returns 502.
func TestRunWinningAppRequestOversizedResponseFailClosed(t *testing.T) {
	st := &stubExecutionAuthStore{}
	rt := &stubOversizeNativeRuntime{}
	server := &EngineGRPCServer{store: st, restRuntime: rt}
	pin := sandbox.ExactOperationBinding{ServiceID: uuid.New(), ServiceVersionID: uuid.New(), EndpointID: uuid.New()}
	_, runErr := server.runWinningAppRequest(context.Background(), st, &store.AppRequest{
		ID:            uuid.New(),
		ExecutionKind: "native",
	}, appRequestAdmissionContext{
		scope:    &store.AppRuntime{Version: "1.0.0"},
		identity: auth.RuntimeIdentity{AppID: uuid.New(), AppFamilyID: uuid.New(), TokenID: uuid.New()},
		decoded:  restExecutionRequest{Input: json.RawMessage(`{}`)},
		resolvedEntry: &resolvedUnifiedAppEntry{
			EntryID:              "e1",
			PublicPath:           "orders.create",
			EntryKind:            "native",
			NativeOperationID:    "op1",
			AllowedOperationPins: map[string]sandbox.ExactOperationBinding{"op1": pin},
		},
	}, nil, "")
	if runErr == nil || runErr.status != http.StatusBadGateway || runErr.code != "response_too_large" {
		t.Fatalf("expected 502 response_too_large, got %+v", runErr)
	}
	if st.completeCalls != 1 || st.lastCompleteState != "failed" || st.lastCompleteCode != "response_too_large" || len(st.lastCompleteBody) != 0 {
		t.Fatalf("unexpected persisted completion: calls=%d state=%q code=%q bodyLen=%d",
			st.completeCalls, st.lastCompleteState, st.lastCompleteCode, len(st.lastCompleteBody))
	}
}

// TestAppRequestIndeterminateFailureClassification verifies context cancellation
// and HTTP 408/502/503/504 errors classify as unresolved while 400 stays failed.
func TestAppRequestIndeterminateFailureClassification(t *testing.T) {
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if !isIndeterminateAppRequestFailure(cancelledCtx, capabilityExecutionEnvelope{}, nil) {
		t.Fatal("expected cancelled ctx to be classified unresolved")
	}
	if !isIndeterminateAppRequestFailure(context.Background(), capabilityExecutionEnvelope{Status: "indeterminate"}, nil) {
		t.Fatal("expected indeterminate envelope to be classified unresolved")
	}
	for _, code := range []int{http.StatusRequestTimeout, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		if !isIndeterminateAppRequestFailure(context.Background(), capabilityExecutionEnvelope{}, newRESTExecutionError(code, "upstream_err", "boom")) {
			t.Fatalf("expected HTTP %d classified unresolved", code)
		}
	}
	if isIndeterminateAppRequestFailure(context.Background(), capabilityExecutionEnvelope{}, newRESTExecutionError(http.StatusBadRequest, "invalid_request", "bad input")) {
		t.Fatal("expected HTTP 400 to remain definite failure")
	}
}

// TestWaitForAppRequestReauthorizesBeforeReturn verifies a token revoked during
// polling blocks replay on final return.
func TestWaitForAppRequestReauthorizesBeforeReturn(t *testing.T) {
	execID := uuid.New()
	st := &stubExecutionAuthStore{
		appRequest: &store.AppRequest{
			ID:              uuid.New(),
			AccountID:       uuid.New(),
			AppFamilyID:     uuid.New(),
			PublicOperation: "orders.create",
			ExecutionID:     &execID,
			Status:          "succeeded",
		},
	}
	server := &EngineGRPCServer{store: st}
	w := httptest.NewRecorder()
	_, err := server.waitForAppRequest(w, context.Background(), st, st.appRequest, auth.RuntimeIdentity{}, false, 0, func(context.Context, *store.AppRequest) *restExecutionError {
		return newRESTExecutionError(http.StatusForbidden, "operation_not_allowed", "revoked")
	})
	if err == nil || err.status != http.StatusForbidden {
		t.Fatalf("expected 403 from mid-wait revocation check, got %+v", err)
	}
}

// TestUnifiedAppRequestReconcileRejectsMalformedAndOversizedBody verifies
// reconcile returns 400 invalid_request for invalid JSON, unknown fields, and >4 KiB bodies.
func TestUnifiedAppRequestReconcileRejectsMalformedAndOversizedBody(t *testing.T) {
	accountID := uuid.New()
	familyID := uuid.New()
	requestID := uuid.New()
	snapshot, err := accesscontrol.NewAuthorizationSnapshot(1, accesscontrol.Grant{
		Permission: accesscontrol.PermissionAppUnifiedAppManage,
		Resource:   accesscontrol.ResourceRef{Type: accesscontrol.ResourceApp, ID: familyID},
	})
	if err != nil {
		t.Fatal(err)
	}
	actor := accesscontrol.Actor{AccountID: accountID, WorkspaceID: accountID, SubjectID: uuid.New(), Authorization: snapshot}
	st := &stubExecutionAuthStore{}
	router := chi.NewRouter()
	router.Post("/apps/{family_id}/requests/{request_id}/reconcile", UnifiedAppRequestReconcileHandler(st))

	for _, tc := range []struct {
		name string
		body string
	}{
		{"malformed_json", `{"note":`},
		{"unknown_field", `{"extra":"bad"}`},
		{"oversized_body", `{"note":"` + strings.Repeat("a", maxAppRequestReconcileBodyBytes+10) + `"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/apps/"+familyID.String()+"/requests/"+requestID.String()+"/reconcile", bytes.NewBufferString(tc.body))
			req = req.WithContext(accesscontrol.ContextWithActor(req.Context(), actor))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_request") {
				t.Fatalf("expected 400 invalid_request for %s, got %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
		})
	}
	if st.reconcileCalls != 0 {
		t.Fatalf("expected 0 reconcile store calls for invalid bodies, got %d", st.reconcileCalls)
	}
}
