package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/auth"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/google/uuid"
)

type manifestV2FixtureManifest struct {
	ManifestVersion int                      `json:"manifest_version"`
	Fixtures        []manifestV2FixtureEntry `json:"fixtures"`
}

type manifestV2FixtureEntry struct {
	File            string `json:"file"`
	Outcome         string `json:"outcome"`
	CanonicalDigest string `json:"canonical_digest,omitempty"`
}

// TestManifestV2SharedFixtures checks Engine's decoder against every frozen Manifest v2 contract fixture and digest vector.
func TestManifestV2SharedFixtures(t *testing.T) {
	fixtureDir := filepath.Join("testdata", "app-v2")
	manifestBytes, err := os.ReadFile(filepath.Join(fixtureDir, "fixture-manifest.json"))
	if err != nil {
		t.Fatalf("read fixture-manifest.json: %v", err)
	}
	var index manifestV2FixtureManifest
	if err := json.Unmarshal(manifestBytes, &index); err != nil {
		t.Fatalf("decode fixture-manifest.json: %v", err)
	}
	// Guard against silently skipping the suite if the fixture index is empty.
	if len(index.Fixtures) == 0 {
		t.Fatal("fixture-manifest.json contains no fixtures")
	}
	for _, entry := range index.Fixtures {
		t.Run(entry.File, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join(fixtureDir, entry.File))
			if err != nil {
				t.Fatalf("read fixture %s: %v", entry.File, err)
			}
			parsed, parseErr := ParseUnifiedAppManifestV2(raw)
			// Positive fixtures must decode cleanly and match any pinned canonical digest vector.
			if entry.Outcome == "accepted" {
				if parseErr != nil {
					t.Fatalf("expected accepted, got error: %v", parseErr)
				}
				if parsed == nil || parsed.SchemaVersion != UnifiedAppManifestV2SchemaVersion {
					t.Fatalf("unexpected parsed manifest: %#v", parsed)
				}
				// Check canonical SHA-256 vector whenever declared on a positive fixture.
				if entry.CanonicalDigest != "" {
					digest, err := CanonicalManifestV2Digest(raw)
					// Canonicalization failure on an accepted fixture indicates a contract regression.
					if err != nil {
						t.Fatalf("CanonicalManifestV2Digest() error = %v", err)
					}
					// Exact digest equality verifies cross-language canonical JSON parity.
					if digest != entry.CanonicalDigest {
						t.Fatalf("canonical digest = %q, want %q", digest, entry.CanonicalDigest)
					}
				}
				return
			}
			// Negative fixtures must fail with the exact machine-readable contract error code.
			var vErr *ManifestV2ValidationError
			if !errors.As(parseErr, &vErr) {
				t.Fatalf("expected ManifestV2ValidationError(%q), got: %v", entry.Outcome, parseErr)
			}
			if vErr.Code != entry.Outcome {
				t.Fatalf("error code = %q, want %q (full error: %v)", vErr.Code, entry.Outcome, vErr)
			}
		})
	}
}

// TestManifestV2VersionHeaderAndDispatch verifies Phase 0 version-header bounds and v1 rejection / v2 dispatch.
func TestManifestV2VersionHeaderAndDispatch(t *testing.T) {
	v1Raw := []byte(`{"schemaVersion":1,"inputSchema":{},"outputSchema":{},"searchable":[],"selectedOperations":[]}`)
	v2Raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	// Dispatch rejects v1 manifests loudly with unsupported_schema_version now that Manifest v2 is mandatory.
	var v1Err *ManifestV2ValidationError
	if _, err := validateUnifiedAppManifestAnyVersion(v1Raw); !errors.As(err, &v1Err) || v1Err.Code != ManifestV2ErrUnsupportedSchema {
		t.Fatalf("validate v1 = %v, want %q", err, ManifestV2ErrUnsupportedSchema)
	}
	// Valid v2 manifests are accepted and report schema version 2.
	if version, err := validateUnifiedAppManifestAnyVersion(v2Raw); err != nil || version != 2 {
		t.Fatalf("validate v2 = (%d, %v), want (2, nil)", version, err)
	}
	badCases := []struct {
		name string
		raw  []byte
		code string
	}{
		{name: "empty", raw: nil, code: ManifestV2ErrTooLarge},
		{name: "oversized", raw: make([]byte, MaxManifestV2Bytes+1), code: ManifestV2ErrTooLarge},
		{name: "duplicate_schema_version", raw: []byte(`{"schemaVersion":1,"schemaVersion":2}`), code: ManifestV2ErrInvalidJSON},
		{name: "missing_schema_version", raw: []byte(`{}`), code: ManifestV2ErrUnsupportedSchema},
		{name: "float_schema_version", raw: []byte(`{"schemaVersion":2.0}`), code: ManifestV2ErrUnsupportedSchema},
		{name: "string_schema_version", raw: []byte(`{"schemaVersion":"2"}`), code: ManifestV2ErrUnsupportedSchema},
		{name: "unsupported_v3", raw: []byte(`{"schemaVersion":3}`), code: ManifestV2ErrUnsupportedSchema},
		{name: "array_root", raw: []byte(`[]`), code: ManifestV2ErrInvalidJSON},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := validateUnifiedAppManifestAnyVersion(tc.raw)
			var vErr *ManifestV2ValidationError
			if !errors.As(err, &vErr) || vErr.Code != tc.code {
				t.Fatalf("got error %v, want code %q", err, tc.code)
			}
		})
	}
}

// TestApprovalRecordSealAndVerifyTamperRejection checks Engine-owned approval sealing and every tamper vector.
func TestApprovalRecordSealAndVerifyTamperRejection(t *testing.T) {
	v2Raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	manifestDigest, err := CanonicalManifestV2Digest(v2Raw)
	if err != nil {
		t.Fatalf("CanonicalManifestV2Digest() error = %v", err)
	}
	bundleDigest := store.UnifiedAppBundleDigest([]byte("globalThis.FusedUnifiedAppV2={};"))
	record := UnifiedAppApprovalRecord{
		SchemaVersion:    2,
		ManifestDigest:   manifestDigest,
		BundleDigest:     bundleDigest,
		SourceSetDigest:  "sha256:1111111111111111111111111111111111111111111111111111111111111111",
		LockDigest:       "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		CompilerRevision: "compiler-v2.0.0",
		OwnerType:        "team",
		OwnerID:          "11111111-1111-4111-8111-000000000099",
		ApprovalRevision: 1,
		Grants: []UnifiedAppApprovalGrant{
			{
				EntryID:            "entry_get_order",
				OperationID:        "op_get_order",
				ServiceID:          "11111111-1111-4111-8111-000000000101",
				StableOperationKey: "fixture/orders:getOrder",
				GrantSource:        "bucket_default",
				GrantID:            "grant_1",
			},
		},
	}
	sealed, digest, err := SealUnifiedAppApprovalRecord(record)
	if err != nil {
		t.Fatalf("SealUnifiedAppApprovalRecord() error = %v", err)
	}
	// Self-referential approvalDigest must never be emitted in the sealed payload.
	if strings.Contains(string(sealed), "approvalDigest") {
		t.Fatalf("sealed record must exclude self-referential approvalDigest: %s", sealed)
	}
	verified, err := VerifyUnifiedAppApprovalRecord(sealed, digest, bundleDigest, manifestDigest)
	if err != nil {
		t.Fatalf("VerifyUnifiedAppApprovalRecord() valid case error = %v", err)
	}
	if verified.ApprovalRevision != 1 || len(verified.Grants) != 1 {
		t.Fatalf("unexpected verified record: %#v", verified)
	}

	otherDigest := "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	// Binding mismatch on bundleDigest must fail even when the approval seal itself is valid.
	if _, err := VerifyUnifiedAppApprovalRecord(sealed, digest, otherDigest, manifestDigest); err == nil {
		t.Fatal("expected altered bundle digest to be rejected")
	}
	// Binding mismatch on manifestDigest must fail even when the approval seal itself is valid.
	if _, err := VerifyUnifiedAppApprovalRecord(sealed, digest, bundleDigest, otherDigest); err == nil {
		t.Fatal("expected altered manifest digest to be rejected")
	}
	// Altering the outer approval digest must fail constant-time seal verification.
	if _, err := VerifyUnifiedAppApprovalRecord(sealed, otherDigest, bundleDigest, manifestDigest); err == nil {
		t.Fatal("expected altered approval digest to be rejected")
	}
	// Tampering with a grant under the old seal must fail digest verification.
	alteredGrant := []byte(strings.Replace(string(sealed), "entry_get_order", "entry_other", 1))
	if _, err := VerifyUnifiedAppApprovalRecord(alteredGrant, digest, bundleDigest, manifestDigest); err == nil {
		t.Fatal("expected altered grant to be rejected")
	}
	// Adding any unknown field (including approvalDigest) must fail strict decoding even if re-hashed.
	withUnknown := map[string]any{}
	if err := json.Unmarshal(sealed, &withUnknown); err != nil {
		t.Fatalf("unmarshal sealed record: %v", err)
	}
	withUnknown["approvalDigest"] = digest
	unknownRaw, err := json.Marshal(withUnknown)
	if err != nil {
		t.Fatalf("marshal unknown-field record: %v", err)
	}
	rehashedHex, err := canonicaljson.HexSHA256(unknownRaw)
	if err != nil {
		t.Fatalf("rehash unknown-field record: %v", err)
	}
	rehashedDigest := "sha256:" + rehashedHex
	if _, err := VerifyUnifiedAppApprovalRecord(unknownRaw, rehashedDigest, bundleDigest, manifestDigest); err == nil {
		t.Fatal("expected unknown field (approvalDigest) to be rejected even when re-hashed")
	}
}

// TestUnifiedAppV2NotServablePhase0Gate verifies Phase 1 per-entry enforcement replaces
// the Phase 0 501 gate: private/unknown names return 404, restricted tokens return 403,
// and malformed v2 manifests fail closed with 503 bundle_invalid.
func TestUnifiedAppV2NotServablePhase0Gate(t *testing.T) {
	v2Raw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	runtime := &restRuntimeTestDouble{}
	router, fixture, familyID := newCapabilityRouteFixture(runtime, nil)
	fixture.bundle.Manifest = v2Raw
	fixture.bundle.BundleJS = "globalThis.FusedUnifiedAppV2={};"

	// Unexported names (including legacy "execute" and internal entry IDs) must return 404 without raw fallback.
	for _, hidden := range []string{"execute", "entry_get_order", "getOrder"} {
		resp := performRESTExecution(t, fixture.server, familyID, "fsk_test", `{"operation":"`+hidden+`","input":{"id":"1"}}`, "")
		if resp.Code != http.StatusNotFound || !strings.Contains(resp.Body.String(), "operation_not_found") {
			t.Fatalf("hidden v2 op %q status=%d body=%s, want 404 operation_not_found", hidden, resp.Code, resp.Body.String())
		}
	}
	if runtime.connects != 0 {
		t.Fatalf("hidden v2 ops must never connect raw runtime, got connects=%d", runtime.connects)
	}

	// Valid public export denied by a restricted token must return 403 operation_not_allowed.
	base := fixture.Store.(*grpcRuntimeStore)
	fixture.server.tokenValidator = appTestValidator{identity: auth.RuntimeIdentity{
		AccountID: base.accountID, AppFamilyID: familyID, AppID: fixture.bundle.AppID,
		TokenID: uuid.New(), AppVersion: "1.0.0", Kind: store.AppKindUnifiedApp, Status: store.AppStatusActive,
		TokenPolicy: store.AppTokenPolicy{AllowAll: false, AllowedOperations: []string{"other.export"}},
	}}
	deniedResp := performRESTExecution(t, fixture.server, familyID, "fsk_test", `{"operation":"orders.get","input":{"id":"1"}}`, "")
	if deniedResp.Code != http.StatusForbidden || !strings.Contains(deniedResp.Body.String(), "operation_not_allowed") {
		t.Fatalf("restricted token v2 response status=%d body=%s, want 403 operation_not_allowed", deniedResp.Code, deniedResp.Body.String())
	}

	// An invalid v2 manifest must still fail closed as bundle_invalid.
	invalidV2, err := os.ReadFile(filepath.Join("testdata", "app-v2", "negative_dangling_operation_id.json"))
	if err != nil {
		t.Fatalf("read negative_dangling_operation_id.json: %v", err)
	}
	fixture.bundle.Manifest = invalidV2
	invalidResp := performRESTExecution(t, fixture.server, familyID, "fsk_test", `{"operation":"orders.get","input":{"id":"1"}}`, "")
	if invalidResp.Code != http.StatusServiceUnavailable || !strings.Contains(invalidResp.Body.String(), "bundle_invalid") {
		t.Fatalf("invalid v2 response status=%d body=%s, want 503 bundle_invalid", invalidResp.Code, invalidResp.Body.String())
	}
	// Verify the mounted chi route fails closed with 503 for invalid v2 manifests.
	req := httptest.NewRequest(http.MethodPost, "/v1/apps/"+familyID.String()+"/executions", strings.NewReader(`{"operation":"orders.get","input":{"id":"1"}}`))
	req.Header.Set("Authorization", "Bearer fsk_test")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("router invalid v2 status=%d body=%s, want 503", rec.Code, rec.Body.String())
	}
}

// assertManifestV2ErrorCode asserts ParseUnifiedAppManifestV2 fails with the expected stable code.
func assertManifestV2ErrorCode(t *testing.T, raw []byte, wantCode string) {
	t.Helper()
	_, err := ParseUnifiedAppManifestV2(raw)
	var validationErr *ManifestV2ValidationError
	// Every negative case must surface a typed ManifestV2ValidationError for contract parity.
	if !errors.As(err, &validationErr) {
		t.Fatalf("expected error code %s, got %v", wantCode, err)
	}
	// Verify the exact stable code rather than only matching error non-nilness.
	if validationErr.Code != wantCode {
		t.Fatalf("error code = %s, want %s (err=%v)", validationErr.Code, wantCode, err)
	}
}

// mutateManifestJSON unmarshals a baseline fixture, applies one mutation, and remarshals it for negative testing.
func mutateManifestJSON(t *testing.T, base []byte, mutate func(doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	// Fail fast if the shared baseline fixture ever stops decoding into a generic map.
	if err := json.Unmarshal(base, &doc); err != nil {
		t.Fatalf("unmarshal base manifest: %v", err)
	}
	mutate(doc)
	encoded, err := json.Marshal(doc)
	// Unexpected marshal failure signals a test bug rather than a validator rejection.
	if err != nil {
		t.Fatalf("marshal mutated manifest: %v", err)
	}
	return encoded
}

// firstObject extracts the first map element from a manifest slice field inside mutation tests.
func firstObject(t *testing.T, doc map[string]any, key string) map[string]any {
	t.Helper()
	items, ok := doc[key].([]any)
	// Ensure mutation tests fail loudly when the expected baseline element is missing.
	if !ok || len(items) == 0 {
		t.Fatalf("expected non-empty array for %s", key)
	}
	item, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("expected object at %s[0]", key)
	}
	return item
}

// TestManifestV2RejectsExplicitNullOptionalFields ensures explicit null never masquerades as omission.
func TestManifestV2RejectsExplicitNullOptionalFields(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(doc map[string]any)
	}{
		{"app.ownerRef", func(doc map[string]any) { doc["app"].(map[string]any)["ownerRef"] = nil }},
		{"service.authPolicy", func(doc map[string]any) { firstObject(t, doc, "services")["authPolicy"] = nil }},
		{"service.defaultHeaders", func(doc map[string]any) { firstObject(t, doc, "services")["defaultHeaders"] = nil }},
		{"service.defaultHeaders.nullVal", func(doc map[string]any) {
			firstObject(t, doc, "services")["defaultHeaders"] = map[string]any{"X-Test": nil}
		}},
		{"service.dynamicHeaders", func(doc map[string]any) { firstObject(t, doc, "services")["dynamicHeaders"] = nil }},
		{"service.compiledPolicy", func(doc map[string]any) { firstObject(t, doc, "services")["compiledPolicy"] = nil }},
		{"service.parentLineage", func(doc map[string]any) { firstObject(t, doc, "services")["parentLineage"] = nil }},
		{"operation.protocolMeta", func(doc map[string]any) { firstObject(t, doc, "operations")["protocolMeta"] = nil }},
		{"operation.selectors", func(doc map[string]any) { firstObject(t, doc, "operations")["selectors"] = nil }},
		{"operation.policy", func(doc map[string]any) { firstObject(t, doc, "operations")["policy"] = nil }},
		{"entry.recovery", func(doc map[string]any) { firstObject(t, doc, "entries")["recovery"] = nil }},
		{"entry.searchable", func(doc map[string]any) { firstObject(t, doc, "entries")["searchable"] = nil }},
		{"entry.dataCapabilities", func(doc map[string]any) { firstObject(t, doc, "entries")["dataCapabilities"] = nil }},
		{"entry.snapshot", func(doc map[string]any) { firstObject(t, doc, "entries")["snapshot"] = nil }},
		{"entry.stepRecovery", func(doc map[string]any) { firstObject(t, doc, "entries")["stepRecovery"] = nil }},
		{"entry.description", func(doc map[string]any) { firstObject(t, doc, "entries")["description"] = nil }},
		{"delivery.mcp", func(doc map[string]any) { doc["delivery"].(map[string]any)["mcp"] = nil }},
		{"delivery.mcp.description", func(doc map[string]any) {
			doc["delivery"].(map[string]any)["mcp"] = map[string]any{"enabled": true, "description": nil}
		}},
		{"delivery.sdk", func(doc map[string]any) { doc["delivery"].(map[string]any)["sdk"] = nil }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertManifestV2ErrorCode(t, mutateManifestJSON(t, base, tc.mutate), ManifestV2ErrInvalidField)
		})
	}
}

// TestManifestV2RejectsEmptyOptionalStringsAndAllowsEmptyDescriptions verifies schema minLength parity.
func TestManifestV2RejectsEmptyOptionalStringsAndAllowsEmptyDescriptions(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(doc map[string]any)
	}{
		{"app.ownerRef", func(doc map[string]any) { doc["app"].(map[string]any)["ownerRef"] = "" }},
		{"app.ownerRef.ws", func(doc map[string]any) { doc["app"].(map[string]any)["ownerRef"] = "   " }},
		{"service.parentServiceRef", func(doc map[string]any) { firstObject(t, doc, "services")["parentServiceRef"] = "" }},
		{"service.parentLineage.empty", func(doc map[string]any) { firstObject(t, doc, "services")["parentLineage"] = []any{""} }},
		{"service.bucketRef", func(doc map[string]any) { firstObject(t, doc, "services")["bucketRef"] = " " }},
		{"entry.handlerId", func(doc map[string]any) { firstObject(t, doc, "entries")["handlerId"] = "" }},
		{"entry.nativeOperationId", func(doc map[string]any) { firstObject(t, doc, "entries")["nativeOperationId"] = " " }},
		{"entry.dataCapabilities.empty", func(doc map[string]any) { firstObject(t, doc, "entries")["dataCapabilities"] = []any{""} }},
		{"trigger.eventName", func(doc map[string]any) {
			doc["triggers"] = []any{map[string]any{"id": "t1", "kind": "event", "sourceRef": "src", "eventName": "", "handlerEntryId": firstObject(t, doc, "entries")["id"], "operationIds": []any{}}}
		}},
		{"trigger.scope", func(doc map[string]any) {
			doc["triggers"] = []any{map[string]any{"id": "t1", "kind": "event", "sourceRef": "src", "scope": " ", "handlerEntryId": firstObject(t, doc, "entries")["id"], "operationIds": []any{}}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertManifestV2ErrorCode(t, mutateManifestJSON(t, base, tc.mutate), ManifestV2ErrInvalidField)
		})
	}
	// Schema grants empty string descriptions (no minLength) on entries and delivery.mcp.
	allowedEmptyDesc := mutateManifestJSON(t, base, func(doc map[string]any) {
		firstObject(t, doc, "entries")["description"] = ""
		doc["delivery"].(map[string]any)["mcp"] = map[string]any{"enabled": true, "description": ""}
	})
	if _, err := ParseUnifiedAppManifestV2(allowedEmptyDesc); err != nil {
		t.Fatalf("expected empty descriptions to be accepted, got %v", err)
	}
}

// TestManifestV2InvalidFieldPrecedence verifies blank trigger/lifecycle refs emit invalid_field before lookup.
func TestManifestV2InvalidFieldPrecedence(t *testing.T) {
	base, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	blankTriggerHandler := mutateManifestJSON(t, base, func(doc map[string]any) {
		doc["triggers"] = []any{map[string]any{"id": "t1", "kind": "event", "sourceRef": "src", "handlerEntryId": "   ", "operationIds": []any{}}}
	})
	assertManifestV2ErrorCode(t, blankTriggerHandler, ManifestV2ErrInvalidField)

	blankLifecycleService := mutateManifestJSON(t, base, func(doc map[string]any) {
		entryID := firstObject(t, doc, "entries")["id"]
		doc["lifecycle"] = []any{map[string]any{"phase": "connect", "serviceLocalId": " ", "handlerEntryId": entryID, "operationIds": []any{}}}
	})
	assertManifestV2ErrorCode(t, blankLifecycleService, ManifestV2ErrInvalidField)

	blankLifecycleHandler := mutateManifestJSON(t, base, func(doc map[string]any) {
		serviceID := firstObject(t, doc, "services")["localId"]
		doc["lifecycle"] = []any{map[string]any{"phase": "connect", "serviceLocalId": serviceID, "handlerEntryId": "", "operationIds": []any{}}}
	})
	assertManifestV2ErrorCode(t, blankLifecycleHandler, ManifestV2ErrInvalidField)
}

// TestManifestV2StepRecoveryDecoding verifies nil, true, and false stepRecovery values remain distinct.
func TestManifestV2StepRecoveryDecoding(t *testing.T) {
	// Legacy fixture omits stepRecovery so callers fall back to entry.Snapshot.
	minimalRaw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_minimal.json"))
	if err != nil {
		t.Fatalf("read positive_minimal.json: %v", err)
	}
	minimal, err := ParseUnifiedAppManifestV2(minimalRaw)
	if err != nil {
		t.Fatalf("parse positive_minimal.json: %v", err)
	}
	// Ensure omitted stepRecovery decodes as nil rather than defaulting to false.
	if minimal.Entries[0].StepRecovery != nil {
		t.Fatalf("minimal StepRecovery = %v, want nil", *minimal.Entries[0].StepRecovery)
	}
	// Enabled stepRecovery fixture decodes StepRecovery=*true with automatic recovery bounds.
	enabledRaw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_step_recovery_default.json"))
	if err != nil {
		t.Fatalf("read positive_step_recovery_default.json: %v", err)
	}
	enabled, err := ParseUnifiedAppManifestV2(enabledRaw)
	if err != nil {
		t.Fatalf("parse positive_step_recovery_default.json: %v", err)
	}
	// Enabled stepRecovery must stay *true alongside Snapshot=true.
	if enabled.Entries[0].StepRecovery == nil || !*enabled.Entries[0].StepRecovery || !enabled.Entries[0].Snapshot {
		t.Fatalf("enabled StepRecovery/Snapshot = %v/%v, want true/true", enabled.Entries[0].StepRecovery, enabled.Entries[0].Snapshot)
	}
	// Verify enabled stepRecovery preserves the declared automatic recovery policy bounds.
	wantRecovery := ManifestV2RecoveryPolicy{Mode: "automatic", MaxAttempts: 3, BackoffSeconds: 5}
	if enabled.Entries[0].Recovery == nil || *enabled.Entries[0].Recovery != wantRecovery {
		t.Fatalf("enabled Recovery = %+v, want %+v", enabled.Entries[0].Recovery, &wantRecovery)
	}
	// Disabled stepRecovery fixture decodes StepRecovery=*false without forcing snapshot or recovery.
	disabledRaw, err := os.ReadFile(filepath.Join("testdata", "app-v2", "positive_step_recovery_disabled.json"))
	if err != nil {
		t.Fatalf("read positive_step_recovery_disabled.json: %v", err)
	}
	disabled, err := ParseUnifiedAppManifestV2(disabledRaw)
	if err != nil {
		t.Fatalf("parse positive_step_recovery_disabled.json: %v", err)
	}
	// Disabled stepRecovery must stay *false alongside Snapshot=false.
	if disabled.Entries[0].StepRecovery == nil || *disabled.Entries[0].StepRecovery || disabled.Entries[0].Snapshot {
		t.Fatalf("disabled StepRecovery/Snapshot = %v/%v, want false/false", disabled.Entries[0].StepRecovery, disabled.Entries[0].Snapshot)
	}
	// Ensure disabled stepRecovery leaves Recovery unset rather than injecting a default policy.
	if disabled.Entries[0].Recovery != nil {
		t.Fatalf("disabled Recovery = %+v, want nil", disabled.Entries[0].Recovery)
	}
}
