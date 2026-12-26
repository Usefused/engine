package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// TestAppRequestLifecycleReconcileExpiryAndAuthScope verifies all 4 H6 fence lifecycle fixes
// end-to-end across HTTP execution, operator reconciliation, stale native recovery, and RBAC:
// (a) reconcile dispositions (default/allow_retry, record_outcome, fail_closed) never emit 502;
// (b) expired terminal fences (expires_at <= NOW()) release keys immediately without waiting for sweeps;
// (c) crashed native writes (execution_id IS NULL) recover to unresolved rather than hanging in_progress;
// (d) auth_scope_json records effective default bucket + normalized selectors and enforces live bucket.use.
func TestAppRequestLifecycleReconcileExpiryAndAuthScope(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Require DATABASE_URL so durable Postgres fences and RBAC queries run against real SQL.
	if baseDSN == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Fail immediately if Engine schema bootstrap fails on the isolated disposable database.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	defer pool.Close()

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{0x66}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_h6life_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"H6 Lifecycle Workspace", "h6-life-owner", "H6 Lifecycle Owner",
		"trace-h6life-", ownerAPIKey, "default-bucket", "alt-bucket")

	slack := newPhase4SlackServer(t)
	slackPostEpID := uuid.New()
	slackSvcID, slackVerID := uuid.New(), uuid.New()
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_workspace_services (service_id, service_slug, service_name)
		VALUES ($1, 'slack', 'Slack')
	`, slackSvcID); err != nil {
		t.Fatalf("insert workspace service slack: %v", err)
	}
	snapshotStore := baseStore.(store.ServiceContractSnapshotStore)
	if _, err := snapshotStore.UpsertServiceContractSnapshot(ctx, store.ServiceContractSnapshot{
		ExecutionContractEnvelope: fusedobject.EngineExecutionContractSupport(),
		ServiceID:                 slackSvcID,
		ServiceVersionID:          slackVerID,
		Version:                   "1.0.0",
		Revision:                  1,
		SourceHash:                "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		ServiceMetadata: fusedobject.ServiceMetadata{
			ID:               slackSvcID,
			ServiceVersionID: slackVerID,
			Name:             "Slack",
			BaseURL:          slack.server.URL,
			Servers: fusedobject.Servers{
				{Name: "production", URL: slack.server.URL, IsDefault: true},
				{Name: "staging", URL: slack.server.URL},
			},
		},
		Endpoints: []fusedobject.Endpoint{{
			ID: slackPostEpID, Name: "postMessage", Method: http.MethodPost, Path: "/chat.postMessage", NormalizedPath: "/chat.postMessage", StableKey: "rest:POST:/chat.postMessage",
			Parameters: fusedobject.Parameters{
				{Name: "channel", In: "query", Required: false, Type: "string"},
				{Name: "text", In: "query", Required: false, Type: "string"},
			},
			Responses: fusedobject.Responses{
				"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
			},
			SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
		}},
	}); err != nil {
		t.Fatalf("UpsertServiceContractSnapshot(slack): %v", err)
	}

	localCache := sandbox.NewLocalObjectCache(baseStore)
	validator := auth.NewTokenValidator(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, localCache, validator, baseStore, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	server := NewEngineGRPCServer(baseStore, nil, masterKey, configRepo, nil, validator, nil)
	t.Cleanup(server.capabilityWorkerManager().Close)

	defaultBucketID := ws.buckets["default-bucket"].ID
	altBucketID := ws.buckets["alt-bucket"].ID
	familyUUID, appUUID, execToken, _ := seedSealedNativeUnifiedAppFixture(
		t, ctx, pool, baseStore, accountID, ws.teamID, defaultBucketID,
		"slack", slackSvcID, slackVerID, slackPostEpID, "postMessage", "rest:POST:/chat.postMessage",
		"slack.postMessage", "on", false,
	)
	familyID := familyUUID.String()

	root := chi.NewRouter()
	MountAppExecutionRoute(root, server)
	root.Group(func(mgmt chi.Router) {
		mgmt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Enforce management API key authentication on the reconcile route.
				if r.Header.Get("X-API-Key") != ownerAPIKey && r.Header.Get("Authorization") != "Bearer "+ownerAPIKey {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(accesscontrol.ContextWithActor(r.Context(), ws.ownerActor)))
			})
		})
		mgmt.Post("/apps/{family_id}/requests/{request_id}/reconcile", UnifiedAppRequestReconcileHandler(baseStore))
	})
	httpSrv := httptest.NewServer(root)
	defer httpSrv.Close()

	// slackQueryInput builds the flat native parameter object matching postMessage query parameters.
	slackQueryInput := func(text string) map[string]any {
		return map[string]any{"channel": "incidents", "text": text}
	}

	// createUnresolvedVia503 triggers an ambiguous upstream 503 and returns the unresolved request ID.
	createUnresolvedVia503 := func(t *testing.T, idemKey, text string) uuid.UUID {
		t.Helper()
		before := slack.count()
		slack.setStatus(http.StatusServiceUnavailable)
		_, _, _, reqErr := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": idemKey},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput(text)},
		)
		slack.setStatus(http.StatusOK)
		// Abort if transport failed unexpectedly before reaching the Engine handler.
		if reqErr != nil || slack.count() != before+1 {
			t.Fatalf("seed unresolved(%s): err=%v slackBefore=%d slackNow=%d", idemKey, reqErr, before, slack.count())
		}
		var reqID uuid.UUID
		if err := pool.QueryRow(ctx, `
			SELECT id FROM fused_app_requests
			WHERE app_family_id = $1 AND status = 'unresolved'
			ORDER BY created_at DESC LIMIT 1
		`, familyUUID).Scan(&reqID); err != nil {
			t.Fatalf("lookup unresolved request ID(%s): %v", idemKey, err)
		}
		return reqID
	}

	// -------------------------------------------------------------------------
	// H6(a): Operator reconciliation dispositions (never 502 Bad Gateway)
	// -------------------------------------------------------------------------
	t.Run("reconcile_dispositions_never_502", func(t *testing.T) {
		slack.reset()
		// 1. Default note-only reconcile (allow_retry) lets the next retry reserve and execute cleanly.
		reqRetryID := createUnresolvedVia503(t, "h6-rec-default-retry", "first-attempt")
		recSt, recBody := doTestJSON(t, httpSrv.Client(), http.MethodPost,
			httpSrv.URL+"/apps/"+familyID+"/requests/"+reqRetryID.String()+"/reconcile",
			ownerAPIKey, "", map[string]any{"note": "Provider confirmed message was dropped"})
		if recSt != http.StatusOK {
			t.Fatalf("reconcile(note-only) status=%d body=%s", recSt, string(recBody))
		}
		stAfter, hdrAfter, bodyAfter, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-rec-default-retry"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("first-attempt")},
		)
		if err != nil || stAfter != http.StatusOK || hdrAfter.Get("Idempotency-Replayed") == "true" || slack.count() != 2 {
			t.Fatalf("expected fresh 200 execution after note-only reconcile, got err=%v status=%d hdr=%v slack=%d body=%s",
				err, stAfter, hdrAfter, slack.count(), string(bodyAfter))
		}

		// 2. record_outcome replays the operator-supplied 200 JSON payload without hitting Slack.
		reqOutcomeID := createUnresolvedVia503(t, "h6-rec-record-outcome", "recorded-attempt")
		recSt2, recBody2 := doTestJSON(t, httpSrv.Client(), http.MethodPost,
			httpSrv.URL+"/apps/"+familyID+"/requests/"+reqOutcomeID.String()+"/reconcile",
			ownerAPIKey, "", map[string]any{
				"disposition":     "record_outcome",
				"note":            "Confirmed delivered out-of-band",
				"response_status": 200,
				"response_body":   map[string]any{"ok": true, "ts": "reconciled.0001"},
			})
		if recSt2 != http.StatusOK {
			t.Fatalf("reconcile(record_outcome) status=%d body=%s", recSt2, string(recBody2))
		}
		beforeReplay := slack.count()
		stOut, hdrOut, bodyOut, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-rec-record-outcome"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("recorded-attempt")},
		)
		if err != nil || stOut != http.StatusOK || hdrOut.Get("Idempotency-Replayed") != "true" || slack.count() != beforeReplay {
			t.Fatalf("expected 200 replay of recorded outcome with 0 Slack calls, got err=%v status=%d hdr=%v slack=%d/%d body=%s",
				err, stOut, hdrOut, slack.count(), beforeReplay, string(bodyOut))
		}
		outEnv := decodePhase4Envelope(t, bodyOut)
		if string(outEnv.Output) != `{"ok":true,"ts":"reconciled.0001"}` {
			t.Fatalf("replayed reconciled output = %s, want {\"ok\":true,\"ts\":\"reconciled.0001\"}", string(outEnv.Output))
		}

		// 3. fail_closed returns deterministic 409 idempotency_reconciled_closed without hitting Slack.
		reqClosedID := createUnresolvedVia503(t, "h6-rec-fail-closed", "closed-attempt")
		recSt3, recBody3 := doTestJSON(t, httpSrv.Client(), http.MethodPost,
			httpSrv.URL+"/apps/"+familyID+"/requests/"+reqClosedID.String()+"/reconcile",
			ownerAPIKey, "", map[string]any{
				"disposition": "fail_closed",
				"note":        "Do not allow key reuse",
			})
		if recSt3 != http.StatusOK {
			t.Fatalf("reconcile(fail_closed) status=%d body=%s", recSt3, string(recBody3))
		}
		beforeClosed := slack.count()
		stClosed, hdrClosed, bodyClosed, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-rec-fail-closed"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("closed-attempt")},
		)
		if err != nil || stClosed != http.StatusConflict || phase4ErrorCode(bodyClosed) != "idempotency_reconciled_closed" || hdrClosed.Get("Idempotency-Replayed") != "true" || slack.count() != beforeClosed {
			t.Fatalf("expected 409 idempotency_reconciled_closed without Slack call, got err=%v status=%d hdr=%v body=%s",
				err, stClosed, hdrClosed, string(bodyClosed))
		}
	})

	// -------------------------------------------------------------------------
	// H6(b): Immediate expiry check before 5-minute cleanup sweep
	// -------------------------------------------------------------------------
	t.Run("immediate_expiry_allows_fresh_execution", func(t *testing.T) {
		slack.reset()
		st1, _, body1, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-immediate-exp"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("v1")},
		)
		if err != nil || st1 != http.StatusOK || slack.count() != 1 {
			t.Fatalf("initial call failed: err=%v status=%d body=%s", err, st1, string(body1))
		}
		env1 := decodePhase4Envelope(t, body1)

		// Age expires_at into the past WITHOUT running DeleteExpiredAppRequests.
		if _, err := pool.Exec(ctx, `
			UPDATE fused_app_requests
			SET completed_at = NOW() - INTERVAL '25 hours', expires_at = NOW() - INTERVAL '1 second'
			WHERE app_family_id = $1 AND execution_id IS NULL AND status = 'succeeded'
		`, familyUUID); err != nil {
			t.Fatalf("backdate expires_at: %v", err)
		}

		st2, hdr2, body2, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-immediate-exp"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("v2-fresh")},
		)
		if err != nil || st2 != http.StatusOK || hdr2.Get("Idempotency-Replayed") == "true" || slack.count() != 2 {
			t.Fatalf("expected immediate fresh execution after TTL expiry, got err=%v status=%d hdr=%v slack=%d body=%s",
				err, st2, hdr2, slack.count(), string(body2))
		}
		env2 := decodePhase4Envelope(t, body2)
		if string(env2.Output) == string(env1.Output) {
			t.Fatalf("expired fence replayed stale output %s", string(env2.Output))
		}
	})

	// -------------------------------------------------------------------------
	// H6(c): Crashed native write fence recovery (execution_id IS NULL)
	// -------------------------------------------------------------------------
	t.Run("crashed_native_fence_recovers_to_unresolved", func(t *testing.T) {
		slack.reset()
		// Start a gated call and cancel/simulate an abandoned running native row directly in Postgres.
		keyRaw, keyHash, keyErr := validateOptionalAppRequestIdempotencyKey("h6-crashed-native")
		if keyErr != nil || keyRaw == "" {
			t.Fatalf("validateOptionalAppRequestIdempotencyKey: %v", keyErr)
		}
		fp, err := computeAppRequestFingerprint("slack.postMessage", restExecutionRequest{
			Operation: "slack.postMessage",
			Input:     json.RawMessage(`{"channel":"incidents","text":"crashed"}`),
		}, map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel": map[string]any{"type": "string"},
				"text":    map[string]any{"type": "string"},
			},
		})
		if err != nil {
			t.Fatalf("computeAppRequestFingerprint: %v", err)
		}
		var principalID uuid.UUID
		if err := pool.QueryRow(ctx, `SELECT principal_id FROM fused_app_tokens WHERE app_family_id = $1 LIMIT 1`, familyUUID).Scan(&principalID); err != nil {
			t.Fatalf("query principal_id: %v", err)
		}
		authScopeJSON, err := encodeAppRequestAuthScope(auth.RuntimeIdentity{
			TokenPolicy: store.AppTokenPolicy{AllowAll: true},
			BindingMode: store.AppTokenBindingDynamic,
		}, nil, &defaultBucketID, nil)
		if err != nil {
			t.Fatalf("encodeAppRequestAuthScope: %v", err)
		}
		reqStore := baseStore.(store.AppRequestStore)
		crashedRow, created, err := reqStore.ReserveAppRequest(ctx, store.AppRequest{
			AccountID:          accountID,
			AppFamilyID:        familyUUID,
			PublicOperation:    "slack.postMessage",
			CallerPrincipalID:  principalID,
			IdempotencyKeyHash: keyHash,
			RequestFingerprint: fp,
			OriginalAppID:      appUUID,
			OriginalAppVersion: "1.0.0",
			OriginalEntryID:    "entry_native_post",
			AuthScopeJSON:      authScopeJSON,
			ExecutionKind:      "native",
		}, nil)
		if err != nil || !created {
			t.Fatalf("ReserveAppRequest crashed native: created=%v err=%v", created, err)
		}
		if err := reqStore.MarkAppRequestRunning(ctx, crashedRow.ID); err != nil {
			t.Fatalf("MarkAppRequestRunning: %v", err)
		}
		if _, err := pool.Exec(ctx, `UPDATE fused_app_requests SET updated_at = NOW() - INTERVAL '10 minutes' WHERE id = $1`, crashedRow.ID); err != nil {
			t.Fatalf("age crashed native row: %v", err)
		}
		recoveryStore := baseStore.(store.ExecutionResultRecoveryStore)
		if _, err := recoveryStore.RecoverStaleExecutionResults(ctx, time.Now().Add(-2*time.Minute), 100); err != nil {
			t.Fatalf("RecoverStaleExecutionResults: %v", err)
		}

		// Retrying over HTTP must return 409 idempotency_unresolved (not 409 idempotency_in_progress!) with 0 Slack calls.
		stCrash, _, bodyCrash, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-crashed-native"},
			map[string]any{"operation": "slack.postMessage", "input": slackQueryInput("crashed")},
		)
		if err != nil || stCrash != http.StatusConflict || phase4ErrorCode(bodyCrash) != "idempotency_unresolved" || slack.count() != 0 {
			t.Fatalf("expected 409 idempotency_unresolved after crashed native recovery, got err=%v status=%d slack=%d body=%s",
				err, stCrash, slack.count(), string(bodyCrash))
		}
	})

	// -------------------------------------------------------------------------
	// H6(d): Complete auth_scope_json (effective default bucket + selector + RBAC revocation)
	// -------------------------------------------------------------------------
	t.Run("auth_scope_default_bucket_selector_and_revocation", func(t *testing.T) {
		slack.reset()
		st1, _, body1, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-auth-scope-key"},
			map[string]any{
				"operation": "slack.postMessage",
				"selector":  map[string]any{"environment": "PRODUCTION"},
				"input":     slackQueryInput("scoped"),
			},
		)
		if err != nil || st1 != http.StatusOK || slack.count() != 1 {
			t.Fatalf("initial scoped call failed: err=%v status=%d body=%s", err, st1, string(body1))
		}

		// Confirm auth_scope_json persisted effective_bucket_id (default bucket) and normalized selector.
		var rawScope []byte
		if err := pool.QueryRow(ctx, `
			SELECT auth_scope_json FROM fused_app_requests
			WHERE app_family_id = $1
			ORDER BY created_at DESC LIMIT 1
		`, familyUUID).Scan(&rawScope); err != nil {
			t.Fatalf("query auth_scope_json: %v", err)
		}
		var parsedScope appRequestAuthScope
		if err := json.Unmarshal(rawScope, &parsedScope); err != nil {
			t.Fatalf("unmarshal auth_scope_json: %v (%s)", err, string(rawScope))
		}
		if parsedScope.BucketID != "" || parsedScope.EffectiveBucketID != defaultBucketID.String() {
			t.Fatalf("unexpected bucket fields in auth_scope_json: %+v (want effective=%s)", parsedScope, defaultBucketID)
		}
		if parsedScope.Selector == nil || parsedScope.Selector.Environment != "production" {
			t.Fatalf("expected normalized selector.environment='production', got %+v", parsedScope.Selector)
		}

		// 1. Same normalized selector ("production" lowercase) replays cleanly with 200 OK.
		stSameSel, hdrSameSel, _, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-auth-scope-key"},
			map[string]any{
				"operation": "slack.postMessage",
				"selector":  map[string]any{"environment": "PRODUCTION"},
				"input":     slackQueryInput("scoped"),
			},
		)
		if err != nil || stSameSel != http.StatusOK || hdrSameSel.Get("Idempotency-Replayed") != "true" || slack.count() != 1 {
			t.Fatalf("expected replay with matching selector, got err=%v status=%d hdr=%v slack=%d", err, stSameSel, hdrSameSel, slack.count())
		}

		// 2. Changing selector (staging or end_user_ref) rejects replay with 403 Forbidden and 0 Slack calls.
		stDiffSel, _, bodyDiffSel, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-auth-scope-key"},
			map[string]any{
				"operation": "slack.postMessage",
				"selector":  map[string]any{"environment": "staging", "end_user_ref": "bob"},
				"input":     slackQueryInput("scoped"),
			},
		)
		if err != nil || stDiffSel != http.StatusForbidden || slack.count() != 1 {
			t.Fatalf("expected 403 on changed selector, got err=%v status=%d slack=%d body=%s", err, stDiffSel, slack.count(), string(bodyDiffSel))
		}

		// 3. Changing the app family's default runtime bucket rejects replay with 403 Forbidden and 0 Slack calls.
		if _, err := pool.Exec(ctx, `UPDATE fused_app_family_buckets SET bucket_id = $1 WHERE app_family_id = $2 AND service_id IS NULL`, altBucketID, familyUUID); err != nil {
			t.Fatalf("repoint app default bucket: %v", err)
		}
		localCache.InvalidateAppRuntime(appUUID.String())
		stDiffDefBucket, _, bodyDiffDefBucket, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-auth-scope-key"},
			map[string]any{
				"operation": "slack.postMessage",
				"selector":  map[string]any{"environment": "PRODUCTION"},
				"input":     slackQueryInput("scoped"),
			},
		)
		// Restore original default bucket immediately after checking mismatch rejection.
		if _, errRestore := pool.Exec(ctx, `UPDATE fused_app_family_buckets SET bucket_id = $1 WHERE app_family_id = $2 AND service_id IS NULL`, defaultBucketID, familyUUID); errRestore != nil {
			t.Fatalf("restore app default bucket: %v", errRestore)
		}
		localCache.InvalidateAppRuntime(appUUID.String())
		if err != nil || stDiffDefBucket != http.StatusForbidden || slack.count() != 1 {
			t.Fatalf("expected 403 when effective default bucket changed, got err=%v status=%d slack=%d body=%s",
				err, stDiffDefBucket, slack.count(), string(bodyDiffDefBucket))
		}

		// 4. Revoking bucket.use RBAC permission on the family's default bucket rejects replay with 403 Forbidden.
		if _, err := pool.Exec(ctx, `DELETE FROM fused_role_permissions WHERE permission = 'bucket.use'`); err != nil {
			t.Fatalf("revoke bucket.use permission: %v", err)
		}
		stRevokedBucket, _, bodyRevokedBucket, err := doPhase4Exec(ctx, httpSrv.Client(), httpSrv.URL, familyID, execToken,
			map[string]string{"Idempotency-Key": "h6-auth-scope-key"},
			map[string]any{
				"operation": "slack.postMessage",
				"selector":  map[string]any{"environment": "PRODUCTION"},
				"input":     slackQueryInput("scoped"),
			},
		)
		if err != nil || stRevokedBucket != http.StatusForbidden || phase4ErrorCode(bodyRevokedBucket) != "bucket_selection_denied" || slack.count() != 1 {
			t.Fatalf("expected 403 bucket_selection_denied after revoking default bucket access, got err=%v status=%d slack=%d body=%s",
				err, stRevokedBucket, slack.count(), string(bodyRevokedBucket))
		}
	})
}
