package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/Usefused/engine/internal/shared/config"
	"github.com/Usefused/engine/internal/shared/db"
	"github.com/Usefused/engine/internal/shared/fusedobject"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedSealedNativeUnifiedAppFixture creates a runnable, promoted, sealed Manifest v2 Unified App
// version with concrete v3 selections and an active execution token in Postgres.
func seedSealedNativeUnifiedAppFixture(
	t *testing.T,
	ctx context.Context,
	pool *pgxpool.Pool,
	baseStore store.Store,
	accountID uuid.UUID,
	ownerTeamID uuid.UUID,
	bucketID uuid.UUID,
	serviceKey string,
	serviceID uuid.UUID,
	serviceVersionID uuid.UUID,
	endpointID uuid.UUID,
	endpointName string,
	stableKey string,
	exportPath string,
	idempotencyMode string,
	hostedMCP bool,
) (familyID, appID uuid.UUID, rawToken string, identity auth.RuntimeIdentity) {
	t.Helper()
	familyID = uuid.New()
	appID = uuid.New()
	tokenID := uuid.New()
	principalID := uuid.New()
	rawToken = "fsk_test_" + strings.ReplaceAll(tokenID.String(), "-", "")
	tokenSum := sha256.Sum256([]byte(rawToken))
	tokenHash := hex.EncodeToString(tokenSum[:])

	manifestRaw := makeTestManifestV2(t, testManifestV2Options{
		Name:              "mcp-fence-" + familyID.String()[:8],
		Version:           "1.0.0",
		ExportPath:        exportPath,
		EntryID:           "entry_native_post",
		EntryKind:         "native",
		NativeOperationID: "op_post_msg",
		Input: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"channel": map[string]any{"type": "string"},
				"text":    map[string]any{"type": "string"},
			},
		},
		Operations: []ManifestV2OperationPin{{
			ID:               "op_post_msg",
			ServiceLocalID:   "svc_" + serviceKey,
			Service:          serviceKey,
			Operation:        endpointName,
			StableKey:        stableKey,
			ServiceID:        serviceID.String(),
			ServiceVersionID: serviceVersionID.String(),
			EndpointID:       endpointID.String(),
		}},
	})
	var manifest UnifiedAppManifestV2
	// Decode the base fixture manifest so idempotency and hosted MCP delivery flags can be customized.
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		t.Fatalf("unmarshal base manifest: %v", err)
	}
	manifest.Entries[0].Idempotency = idempotencyMode
	// Enable hosted MCP delivery when testing Unified App MCP tool execution.
	if hostedMCP {
		manifest.Delivery.MCP = &ManifestV2MCPDeliveryConfig{Enabled: true}
	}
	updatedManifest, err := json.Marshal(manifest)
	// Abort if re-serializing the modified Manifest v2 fails.
	if err != nil {
		t.Fatalf("marshal updated manifest: %v", err)
	}
	canonManifest, err := canonicaljson.Canonicalize(updatedManifest)
	// Require canonical manifest bytes so sealed approval digests verify deterministically.
	if err != nil {
		t.Fatalf("canonicalize manifest: %v", err)
	}
	manifestSum := sha256.Sum256(canonManifest)
	manifestDigest := fmt.Sprintf("sha256:%x", manifestSum)
	bundleJS := "// native-only v2 bundle " + appID.String()
	bundleDigest := store.UnifiedAppBundleDigest([]byte(bundleJS))
	sourceHash := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte("src-"+appID.String())))

	sealedApproval, approvalDigest, err := store.SealUnifiedAppApprovalRecord(store.UnifiedAppApprovalRecord{
		SchemaVersion:    store.UnifiedAppApprovalSchemaVersion,
		ManifestDigest:   manifestDigest,
		BundleDigest:     bundleDigest,
		SourceSetDigest:  manifest.App.SourceSetDigest,
		LockDigest:       sourceHash,
		CompilerRevision: manifest.App.CompilerRevision,
		OwnerType:        "team",
		OwnerID:          ownerTeamID.String(),
		ApprovalRevision: 1,
		Grants: []store.UnifiedAppApprovalGrant{{
			EntryID:            "entry_native_post",
			OperationID:        "op_post_msg",
			ServiceID:          serviceID.String(),
			StableOperationKey: stableKey,
			GrantSource:        "operation_grant",
			GrantID:            "grant_1",
		}},
	})
	// Fail immediately if the v2 approval seal cannot be constructed.
	if err != nil {
		t.Fatalf("SealUnifiedAppApprovalRecord: %v", err)
	}

	selectionsRaw, err := json.Marshal([]models.SDKSelection{{
		SchemaVersion:    models.AppSelectionSchemaVersion,
		ServiceID:        serviceID,
		ServiceVersionID: serviceVersionID,
		EndpointIDs:      []uuid.UUID{endpointID},
		OperationNames:   []string{endpointName},
	}})
	// Fail immediately if the v3 app selections document fails to serialize.
	if err != nil {
		t.Fatalf("marshal selections: %v", err)
	}

	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_app_families (
			app_family_id, account_id, kind, canonical_name, display_name,
			target_language, owner_team_id
		) VALUES ($1, $2, 'unified_app', $3, 'MCP Fence App', 'typescript', $4)
	`, familyID, accountID, "mcp-fence-"+familyID.String()[:8], ownerTeamID); err != nil {
		t.Fatalf("insert fused_app_families: %v", err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_apps (
			app_id, app_family_id, account_id, version, source_hash, config_key,
			status, selections, scope_schema_version, bundle_digest, hosted_mcp
		) VALUES ($1, $2, $3, '1.0.0', $4, $5, 'active', $6::jsonb, $7, $8, $9)
	`, appID, familyID, accountID, sourceHash, "cfg-"+familyID.String()[:8], selectionsRaw, models.AppScopeSchemaVersion, bundleDigest, hostedMCP); err != nil {
		t.Fatalf("insert fused_apps: %v", err)
	}
	// Bind the family default runtime bucket when provided so GetAppRuntime resolves BucketID.
	if bucketID != uuid.Nil {
		if _, err := pool.Exec(ctx, `
			INSERT INTO fused_app_family_buckets (app_family_id, service_id, bucket_id)
			VALUES ($1, NULL, $2)
		`, familyID, bucketID); err != nil {
			t.Fatalf("insert fused_app_family_buckets: %v", err)
		}
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO fused_unified_app_bundles (
			app_id, source_hash, bundle_js, manifest, approval_record, approval_digest
		) VALUES ($1, $2, $3, $4::jsonb, $5::jsonb, $6)
	`, appID, sourceHash, bundleJS, canonManifest, sealedApproval, approvalDigest); err != nil {
		t.Fatalf("insert fused_unified_app_bundles: %v", err)
	}
	var mcpStableAppID *uuid.UUID
	// Pin the stable MCP route to this app version only when hosted MCP delivery is enabled.
	if hostedMCP {
		mcpStableAppID = &appID
	}
	if _, err := pool.Exec(ctx, `
		UPDATE fused_app_families
		SET unified_active_app_id = $1,
		    unified_target_initialized = true,
		    mcp_stable_app_id = $2,
		    mcp_stable_route_initialized = $3
		WHERE app_family_id = $4
	`, appID, mcpStableAppID, hostedMCP, familyID); err != nil {
		t.Fatalf("promote fused_app_families: %v", err)
	}
	issued, err := baseStore.CreateAppToken(ctx, store.AppTokenIssue{
		ID:          tokenID,
		AppFamilyID: familyID,
		PrincipalID: principalID,
		TokenHash:   tokenHash,
		Name:        "primary",
		Policy:      store.AppTokenPolicy{AllowAll: true},
		BindingMode: store.AppTokenBindingDynamic,
	})
	// Abort if issuing the app execution token fails.
	if err != nil {
		t.Fatalf("CreateAppToken: %v", err)
	}
	identity = auth.RuntimeIdentity{
		AccountID:   accountID,
		AppFamilyID: familyID,
		AppID:       appID,
		AppVersion:  "1.0.0",
		TokenID:     issued.ID,
		PrincipalID: issued.PrincipalID,
		Kind:        store.AppKindUnifiedApp,
		HostedMCP:   hostedMCP,
		Status:      store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: true},
		BindingMode: store.AppTokenBindingDynamic,
	}
	return familyID, appID, rawToken, identity
}

// TestExecuteUnifiedAppMCPRequestFencing verifies that Unified App MCP tool execution enforces
// idempotency: "required", deduplicates retries sharing an idempotency_key with 1 provider hit,
// rejects payload mismatches with 409 idempotency_conflict, and pins indeterminate failures in
// status='unresolved' (returning 409 idempotency_unresolved on MCP retry).
func TestExecuteUnifiedAppMCPRequestFencing(t *testing.T) {
	baseDSN := os.Getenv("DATABASE_URL")
	// Require DATABASE_URL so durable Postgres fused_app_requests fencing runs against real SQL.
	if baseDSN == "" {
		t.Skip("DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	dsn := newPhase1DisposableDatabase(t, baseDSN)
	pool, err := db.InitEnginePostgres(ctx, dsn)
	// Abort if Engine schema bootstrap fails on the isolated disposable database.
	if err != nil {
		t.Fatalf("db.InitEnginePostgres: %v", err)
	}
	defer pool.Close()

	baseStore := store.NewPostgresStore(pool)
	configRepo := store.NewPostgresConfigRepository(pool)
	masterKey := bytes.Repeat([]byte{0x55}, 32)
	accountID := uuid.New()
	ownerAPIKey := "fsk_h5mcp_" + hex.EncodeToString([]byte(uuid.NewString()[:8]))

	ws := bootstrapE2EWorkspace(t, ctx, pool, baseStore, accountID,
		"H5 MCP Fence Workspace", "h5-mcp-owner", "H5 MCP Owner",
		"trace-h5mcp-", ownerAPIKey, "mcp-bucket")

	slack := newPhase4SlackServer(t)
	slackPostEpID := uuid.New()
	slackSvcID, slackVerID := seedTestServiceWithEndpoints(t, ctx, pool, baseStore, "slack", "Slack", slack.server.URL, ws.owner.SubjectID, []fusedobject.Endpoint{{
		ID: slackPostEpID, Name: "postMessage", Method: http.MethodPost, Path: "/chat.postMessage", NormalizedPath: "/chat.postMessage", StableKey: "rest:POST:/chat.postMessage",
		Parameters: fusedobject.Parameters{
			{Name: "channel", In: "query", Required: false, Type: "string"},
			{Name: "text", In: "query", Required: false, Type: "string"},
		},
		Responses: fusedobject.Responses{
			"200": {Representations: []fusedobject.ResponseRepresentation{{MediaType: "application/json"}}},
		},
		SecurityRequirements: authrouting.Requirements{{Schemes: []authrouting.Requirement{}}},
	}})

	localCache := sandbox.NewLocalObjectCache(baseStore)
	validator := auth.NewTokenValidator(baseStore)
	sandbox.InitSandbox(chi.NewRouter(), nil, &config.Config{}, localCache, validator, baseStore, nil, nil, sandbox.NewSecretResolver(baseStore, masterKey), nil, "", nil)
	sandbox.SetIdempotencyStore(baseStore)
	t.Cleanup(func() { sandbox.SetIdempotencyStore(nil) })
	server := NewEngineGRPCServer(baseStore, nil, masterKey, configRepo, nil, validator, nil)
	t.Cleanup(server.capabilityWorkerManager().Close)

	familyID, _, _, identity := seedSealedNativeUnifiedAppFixture(
		t, ctx, pool, baseStore, accountID, ws.teamID, ws.buckets["mcp-bucket"].ID,
		"slack", slackSvcID, slackVerID, slackPostEpID, "postMessage", "rest:POST:/chat.postMessage",
		"slack.postMessage", "required", true,
	)

	// 1. Keyless call to idempotency="required" export fails with 400 idempotency_key_required and 0 provider calls.
	_, err = server.ExecuteUnifiedAppMCPOperation(ctx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"hello"}`), nil)
	var mcpErr *sandbox.MCPUnifiedAppCallError
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusBadRequest || mcpErr.Code != "idempotency_key_required" {
		t.Fatalf("expected 400 idempotency_key_required, got err=%v (%#v)", err, mcpErr)
	}
	// Confirm errors.Is compatibility with ErrMCPCapabilityInvalidInput is preserved via Unwrap.
	if !errors.Is(err, sandbox.ErrMCPCapabilityInvalidInput) {
		t.Fatalf("expected errors.Is(err, ErrMCPCapabilityInvalidInput) to remain true, got %v", err)
	}
	if slack.count() != 0 {
		t.Fatalf("keyless required call unexpectedly hit Slack %d times", slack.count())
	}

	// 2. First keyed call executes provider once; duplicate retry with same key replays without re-executing!
	keyedCtx := sandbox.WithMCPIdempotencyKey(ctx, "mcp-idem-dup-1")
	firstRaw, err := server.ExecuteUnifiedAppMCPOperation(keyedCtx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"once"}`), nil)
	if err != nil {
		t.Fatalf("first keyed MCP call failed: %v", err)
	}
	firstEnv := decodePhase4Envelope(t, firstRaw)
	if firstEnv.Status != "succeeded" || firstEnv.ExecutionID == "" || slack.count() != 1 {
		t.Fatalf("first keyed MCP call unexpected: env=%+v slack=%d", firstEnv, slack.count())
	}

	replayRaw, err := server.ExecuteUnifiedAppMCPOperation(keyedCtx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"once"}`), nil)
	if err != nil {
		t.Fatalf("duplicate keyed MCP replay failed: %v", err)
	}
	replayEnv := decodePhase4Envelope(t, replayRaw)
	if replayEnv.ExecutionID != firstEnv.ExecutionID || string(replayEnv.Output) != string(firstEnv.Output) || slack.count() != 1 {
		t.Fatalf("duplicate MCP retry did not replay single execution: first=%+v replay=%+v slack=%d", firstEnv, replayEnv, slack.count())
	}

	// 3. Reusing the same idempotency_key with a different payload fails with 409 idempotency_conflict and 0 extra calls.
	_, err = server.ExecuteUnifiedAppMCPOperation(keyedCtx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"mutated"}`), nil)
	mcpErr = nil
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusConflict || mcpErr.Code != "idempotency_conflict" || slack.count() != 1 {
		t.Fatalf("expected 409 idempotency_conflict with 0 extra Slack hits, got err=%v (%#v) slack=%d", err, mcpErr, slack.count())
	}

	// 4. Indeterminate upstream 503 failure pins fused_app_requests in status='unresolved',
	// and subsequent MCP retry returns 409 idempotency_unresolved without calling Slack again.
	slack.setStatus(http.StatusServiceUnavailable)
	unresCtx := sandbox.WithMCPIdempotencyKey(ctx, "mcp-idem-unres-1")
	_, err = server.ExecuteUnifiedAppMCPOperation(unresCtx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"ambiguous"}`), nil)
	if err == nil || slack.count() != 2 {
		t.Fatalf("expected initial 503 call to fail after 1 Slack attempt (total 2), got err=%v slack=%d", err, slack.count())
	}
	slack.setStatus(http.StatusOK)

	var fenceStatus string
	var fenceExpires *time.Time
	if err := pool.QueryRow(ctx, `
		SELECT status, expires_at FROM fused_app_requests
		WHERE app_family_id = $1 AND public_operation = 'slack.postMessage'
		ORDER BY created_at DESC LIMIT 1
	`, familyID).Scan(&fenceStatus, &fenceExpires); err != nil {
		t.Fatalf("query unresolved MCP fence row: %v", err)
	}
	if fenceStatus != "unresolved" || fenceExpires != nil {
		t.Fatalf("expected durable unresolved MCP fence with NULL expires_at, got status=%q expires=%v", fenceStatus, fenceExpires)
	}

	_, err = server.ExecuteUnifiedAppMCPOperation(unresCtx, identity, "slack.postMessage", json.RawMessage(`{"channel":"incidents","text":"ambiguous"}`), nil)
	mcpErr = nil
	if !errors.As(err, &mcpErr) || mcpErr.Status != http.StatusConflict || mcpErr.Code != "idempotency_unresolved" || slack.count() != 2 {
		t.Fatalf("expected 409 idempotency_unresolved on MCP retry without extra Slack calls, got err=%v (%#v) slack=%d", err, mcpErr, slack.count())
	}
}
