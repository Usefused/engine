package api

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Usefused/engine/internal/engine/sandbox"
	"github.com/Usefused/engine/internal/shared/canonicaljson"
	"github.com/google/uuid"
)

// TestOperationCacheManifestPolicyAndReverseInvalidation verifies Manifest v2 cache policy
// parsing, operation-level override precedence, and reverse clearedBy invalidation mapping.
func TestOperationCacheManifestPolicyAndReverseInvalidation(t *testing.T) {
	svcID := uuid.NewString()
	verID := uuid.NewString()
	readEP := uuid.NewString()
	overrideEP := uuid.NewString()
	writeEP := uuid.NewString()

	manifest := &UnifiedAppManifestV2{
		SchemaVersion: UnifiedAppManifestV2SchemaVersion,
		Services: []ManifestV2ServiceBinding{
			{
				LocalID:          "svc1",
				ServiceKey:       "tracker",
				ServiceID:        svcID,
				ServiceVersionID: verID,
				ContractDigest:   "sha256:svc-digest",
				CompiledPolicy: map[string]any{
					"cache": map[string]any{
						"ttlMs":     float64(60_000),
						"staleMs":   float64(120_000),
						"scope":     "tenant",
						"clearedBy": []any{"updateIssue"},
					},
				},
			},
		},
		Operations: []ManifestV2OperationPin{
			{
				ID:               "op_get",
				ServiceLocalID:   "svc1",
				Service:          "tracker",
				Operation:        "getIssue",
				ServiceID:        svcID,
				ServiceVersionID: verID,
				EndpointID:       readEP,
				Protocol:         "rest",
				ProtocolMeta:     map[string]any{"method": "GET"},
				ContractDigest:   "sha256:op-get",
			},
			{
				ID:               "op_list",
				ServiceLocalID:   "svc1",
				Service:          "tracker",
				Operation:        "listIssues",
				ServiceID:        svcID,
				ServiceVersionID: verID,
				EndpointID:       overrideEP,
				Protocol:         "rest",
				ProtocolMeta:     map[string]any{"method": "GET"},
				ContractDigest:   "sha256:op-list",
				Policy: map[string]any{
					"cache": map[string]any{
						"ttlMs": float64(5_000),
						"scope": "user",
						"key":   []any{"projectId"},
					},
				},
			},
			{
				ID:               "op_update",
				ServiceLocalID:   "svc1",
				Service:          "tracker",
				Operation:        "updateIssue",
				ServiceID:        svcID,
				ServiceVersionID: verID,
				EndpointID:       writeEP,
				Protocol:         "rest",
				ProtocolMeta:     map[string]any{"method": "POST"},
			},
		},
	}

	meta := buildManifestOperationCacheMeta(manifest)
	getMeta, ok := meta[operationCacheBindingKey(svcID, readEP)]
	if !ok || getMeta.Policy == nil {
		t.Fatalf("expected service-level cache policy on getIssue, got %+v", getMeta)
	}
	if getMeta.Policy.TTL != 60*time.Second || getMeta.Policy.Stale != 120*time.Second || getMeta.Policy.Scope != "tenant" {
		t.Fatalf("unexpected getIssue policy: %+v", getMeta.Policy)
	}

	listMeta, ok := meta[operationCacheBindingKey(svcID, overrideEP)]
	if !ok || listMeta.Policy == nil {
		t.Fatalf("expected operation-level override policy on listIssues, got %+v", listMeta)
	}
	if listMeta.Policy.TTL != 5*time.Second || listMeta.Policy.Scope != "user" || len(listMeta.Policy.Key) != 1 {
		t.Fatalf("unexpected listIssues override policy: %+v", listMeta.Policy)
	}

	// updateIssue must carry NO read policy, only the reverse invalidation target for getIssue.
	writeMeta, ok := meta[operationCacheBindingKey(svcID, writeEP)]
	if !ok || writeMeta.Policy != nil {
		t.Fatalf("write operation must not receive a read cache policy, got %+v", writeMeta)
	}
	wantTarget := operationCacheTargetKey(svcID, "getIssue")
	if len(writeMeta.Invalidates) != 1 || writeMeta.Invalidates[0] != wantTarget {
		t.Fatalf("expected updateIssue invalidates=[%s], got %v", wantTarget, writeMeta.Invalidates)
	}

	// Verify attachOperationCacheMeta wires policy and force_refresh cleanly onto ctx.
	ctx := attachOperationCacheMeta(t.Context(), meta, sandbox.ExactOperationBinding{
		ServiceID:  uuid.MustParse(svcID),
		EndpointID: uuid.MustParse(readEP),
	}, true, []byte("secret-master-key-bytes-32-bytes"))
	if sandbox.OperationCachePolicyFromContext(ctx) == nil || !sandbox.ForceCacheRefreshFromContext(ctx) {
		t.Fatal("expected attached cache policy and force refresh flag on context")
	}
}

// TestOperationCacheRESTPhysicalRequestHashIgnoresForceRefresh verifies that toggling
// force_refresh leaves the physical idempotency request hash unchanged with and without pagination.
func TestOperationCacheRESTPhysicalRequestHashIgnoresForceRefresh(t *testing.T) {
	canonicalBytes := func(req restExecutionRequest) []byte {
		t.Helper()
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		canon, err := canonicaljson.Canonicalize(raw)
		if err != nil {
			t.Fatalf("canonicalize request: %v", err)
		}
		return canon
	}
	input := json.RawMessage(`{"id":"123"}`)
	baseReq := restExecutionRequest{Operation: "getIssue", Input: input}
	refreshReq := restExecutionRequest{Operation: "getIssue", Input: input, ForceRefresh: true}
	hBase := restPhysicalRequestHash(baseReq, canonicalBytes(baseReq))
	hRefresh := restPhysicalRequestHash(refreshReq, canonicalBytes(refreshReq))
	if hBase != hRefresh {
		t.Fatalf("force_refresh changed request hash: %s vs %s", hBase, hRefresh)
	}

	// Verify pagination and force_refresh together still match the bare base request hash.
	paginatedRefresh := restExecutionRequest{
		Operation:    "getIssue",
		Input:        input,
		Pagination:   &restPaginationIntent{MaxPages: 2},
		ForceRefresh: true,
	}
	if h := restPhysicalRequestHash(paginatedRefresh, canonicalBytes(paginatedRefresh)); h != hBase {
		t.Fatalf("pagination+force_refresh changed base request hash: %s vs %s", h, hBase)
	}
}
