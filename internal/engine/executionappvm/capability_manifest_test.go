package executionappvm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// stubCatalogHost is a test CapabilityEntryHost recording all admitted catalog calls.
type stubCatalogHost struct {
	calls []CatalogCallRequest
	fn    func(context.Context, CatalogCallRequest) (json.RawMessage, error)
}

// CallCatalog records each admitted request and delegates to fn when configured.
func (s *stubCatalogHost) CallCatalog(ctx context.Context, req CatalogCallRequest) (json.RawMessage, error) {
	s.calls = append(s.calls, req)
	// Return custom stub responses when a test configures dynamic behavior.
	if s.fn != nil {
		return s.fn(ctx, req)
	}
	return json.RawMessage(`{"ok":true}`), nil
}

// stubStorageHost is an in-memory CapabilityStorageHost used to verify opt-in storage delegation.
type stubStorageHost struct {
	data json.RawMessage
}

// DBGet returns the stored execution document or null when unset.
func (s *stubStorageHost) DBGet(context.Context) (json.RawMessage, error) {
	// Mirror Engine storage semantics by returning JSON null when no document exists yet.
	if len(s.data) == 0 {
		return json.RawMessage(`null`), nil
	}
	return s.data, nil
}

// DBSet overwrites the stored in-memory execution document.
func (s *stubStorageHost) DBSet(_ context.Context, data json.RawMessage) error {
	s.data = append([]byte(nil), data...)
	return nil
}

// validManifestJSON returns a canonical multi-entry v1 Capability App manifest for unit tests.
func validManifestJSON() string {
	return `{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": {
			"name": "billing-ops",
			"version": "1.2.3-rc.1+build.9"
		},
		"entries": {
			"refundInvoice": {
				"description": "Issue a full refund for a verified invoice.",
				"idempotency": "required",
				"inputSchema": {
					"$schema": "https://json-schema.org/draft/2020-12/schema",
					"type": "object",
					"properties": { "invoiceId": { "type": "string" } },
					"required": ["invoiceId"],
					"additionalProperties": false
				},
				"outputSchema": {
					"type": "object",
					"properties": { "refundId": { "type": "string" } },
					"required": ["refundId"]
				},
				"operations": ["acme-billing@1.0.0:getInvoice", "acme-billing@1:createRefund"]
			},
			"computeSummary": {
				"idempotency": "on",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": []
			}
		}
	}`
}

// TestParseCapabilityAppManifestValid verifies canonical parsing, optional descriptions, version pins, and sorting.
func TestParseCapabilityAppManifestValid(t *testing.T) {
	manifest, err := ParseCapabilityAppManifest([]byte(validManifestJSON()))
	// Valid multi-entry manifests with explicit idempotency and empty/pinned operation lists must parse cleanly.
	if err != nil {
		t.Fatalf("ParseCapabilityAppManifest failed: %v", err)
	}
	if manifest.SchemaVersion != 1 || manifest.Kind != CapabilityAppKind {
		t.Fatalf("unexpected header: %+v", manifest)
	}
	if manifest.App.Name != "billing-ops" || manifest.App.Version != "1.2.3-rc.1+build.9" {
		t.Fatalf("unexpected app identity: %+v", manifest.App)
	}
	refund, ok := manifest.Entries["refundInvoice"]
	if !ok {
		t.Fatalf("missing refundInvoice entry: %+v", manifest.Entries)
	}
	// Operations must be canonically sorted regardless of wire order.
	if len(refund.Operations) != 2 || refund.Operations[0] != "acme-billing@1.0.0:getInvoice" || refund.Operations[1] != "acme-billing@1:createRefund" {
		t.Fatalf("unexpected refundInvoice operations: %v", refund.Operations)
	}
	compute, ok := manifest.Entries["computeSummary"]
	// Pure compute entries with omitted description and empty operations array are valid.
	if !ok || compute.Description != "" || compute.Idempotency != CapabilityIdempotencyOn || len(compute.Operations) != 0 {
		t.Fatalf("unexpected computeSummary entry: %+v", compute)
	}
}

// TestParseCapabilityAppManifestRejectsInvalidAndLegacy verifies fail-closed rejection of retired fields and malformed inputs.
func TestParseCapabilityAppManifestRejectsInvalidAndLegacy(t *testing.T) {
	baseEntry := `"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:get"]}`

	tooManyOps := make([]string, MaxOperationsPerEntry+1)
	for i := range tooManyOps {
		tooManyOps[i] = fmt.Sprintf(`"acme:op%d"`, i)
	}
	tooManyEntries := make([]string, MaxCapabilityEntries+1)
	for i := range tooManyEntries {
		tooManyEntries[i] = fmt.Sprintf(`"fn%d":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}`, i)
	}

	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ``},
		{"malformed", `{`},
		{"non_object_root", `[]`},
		{"trailing_tokens", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}{}`},
		{"duplicate_root_key", `{"schemaVersion":2,"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"duplicate_entry_key", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `,` + baseEntry + `}}`},
		{"schema_version_0", `{"schemaVersion":0,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"schema_version_2", `{"schemaVersion":2,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"schema_version_string", `{"schemaVersion":"1","kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"schema_version_float", `{"schemaVersion":1.5,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"legacy_kind_unified_app", `{"schemaVersion":1,"kind":"unified_app","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"retired_root_bucket", `{"schemaVersion":1,"kind":"capability_app","bucket":"prod","app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"retired_root_useMcp", `{"schemaVersion":1,"kind":"capability_app","useMcp":{},"app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"retired_root_useSdk", `{"schemaVersion":1,"kind":"capability_app","useSdk":{},"app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"retired_root_selectedOperations", `{"schemaVersion":1,"kind":"capability_app","selectedOperations":[],"app":{"name":"a","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"retired_entry_bucket", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{"fn":{"bucket":"prod","idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"retired_entry_selectedOperations", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0"},"entries":{"fn":{"selectedOperations":["acme:get"],"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"app_extra_field", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"a","version":"1.0.0","bucket":"prod"},"entries":{` + baseEntry + `}}`},
		{"app_uppercase_slug", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"BillingOps","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"app_double_hyphen_slug", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing--ops","version":"1.0.0"},"entries":{` + baseEntry + `}}`},
		{"app_invalid_semver_prefix", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"v1.0.0"},"entries":{` + baseEntry + `}}`},
		{"app_invalid_semver_short", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0"},"entries":{` + baseEntry + `}}`},
		{"empty_entries", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{}}`},
		{"null_entries", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":null}`},
		{"too_many_entries", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{` + strings.Join(tooManyEntries, ",") + `}}`},
		{"reserved_entry_proto", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"__proto__":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"reserved_entry_constructor", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"constructor":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"hyphenated_entry_name", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"refund-invoice":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"missing_idempotency", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"invalid_idempotency", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"auto","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"blank_description", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"description":"   ","idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"null_description", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"description":null,"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"non_object_input_schema", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"string"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"external_ref_schema", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object","$ref":"https://evil.example/s.json"},"outputSchema":{"type":"object"},"operations":[]}}}`},
		{"malformed_output_schema", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object","properties":"not-a-map"},"operations":[]}}}`},
		{"missing_operations", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"}}}}`},
		{"null_operations", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":null}}}`},
		{"duplicate_operations", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:get","acme:get"]}}}`},
		{"wildcard_operation", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:*"]}}}`},
		{"url_operation", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["https://evil.example:443/op"]}}}`},
		{"traversal_operation", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:a..b"]}}}`},
		{"reserved_operation_key", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:constructor"]}}}`},
		{"oversized_operation_version_pin", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme@` + strings.Repeat("9", 70) + `:get"]}}}`},
		{"too_many_operations", `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":[` + strings.Join(tooManyOps, ",") + `]}}}`},
		{"oversized_manifest", strings.Repeat(" ", MaxManifestBytes+1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCapabilityAppManifest([]byte(tc.raw))
			// Every invalid or legacy manifest must fail closed with ErrInvalidCapabilityManifest.
			if !errors.Is(err, ErrInvalidCapabilityManifest) {
				t.Fatalf("case %s: expected ErrInvalidCapabilityManifest, got %v", tc.name, err)
			}
		})
	}
}

// TestParseCatalogCallRequest verifies strict decoding of catalog_call bridge requests and rejection of invalid payloads.
func TestParseCatalogCallRequest(t *testing.T) {
	valid := `{
		"kind": "catalog_call",
		"operation": "acme-billing:getInvoice",
		"input": { "invoiceId": "inv_123" },
		"selector": {
			"environment": "staging",
			"endUserRef": "cust_42",
			"authType": "oauth2",
			"authName": "acme_oauth",
			"resourceId": "res_1"
		},
		"pagination": { "maxPages": 5 },
		"idempotencyKey": "step-key-1"
	}`
	req, err := ParseCatalogCallRequest([]byte(valid))
	// Canonical catalog_call payloads with valid selector, pagination, and idempotencyKey must decode accurately.
	if err != nil {
		t.Fatalf("ParseCatalogCallRequest valid failed: %v", err)
	}
	if req.Operation != "acme-billing:getInvoice" || req.IdempotencyKey != "step-key-1" ||
		req.Selector == nil || req.Selector.Environment != "staging" || req.Selector.ResourceID != "res_1" ||
		req.Pagination == nil || req.Pagination.MaxPages != 5 {
		t.Fatalf("unexpected decoded request: %+v", req)
	}

	invalidCases := []struct {
		name string
		raw  string
	}{
		{"wrong_kind", `{"kind":"legacy_call","operation":"acme:get","input":{}}`},
		{"missing_kind", `{"operation":"acme:get","input":{}}`},
		{"unknown_field_bucket", `{"kind":"catalog_call","operation":"acme:get","input":{},"bucket":"prod"}`},
		{"non_object_input", `{"kind":"catalog_call","operation":"acme:get","input":[1,2]}`},
		{"null_input", `{"kind":"catalog_call","operation":"acme:get","input":null}`},
		{"invalid_operation", `{"kind":"catalog_call","operation":"acme:*","input":{}}`},
		{"null_selector", `{"kind":"catalog_call","operation":"acme:get","input":{},"selector":null}`},
		{"unknown_selector_key", `{"kind":"catalog_call","operation":"acme:get","input":{},"selector":{"bucket":"prod"}}`},
		{"padded_selector", `{"kind":"catalog_call","operation":"acme:get","input":{},"selector":{"environment":" prod "}}`},
		{"control_char_selector", "{\"kind\":\"catalog_call\",\"operation\":\"acme:get\",\"input\":{},\"selector\":{\"environment\":\"prod\\n\"}}"},
		{"zero_max_pages", `{"kind":"catalog_call","operation":"acme:get","input":{},"pagination":{"maxPages":0}}`},
		{"float_max_pages", `{"kind":"catalog_call","operation":"acme:get","input":{},"pagination":{"maxPages":1.5}}`},
		{"overflow_max_pages", `{"kind":"catalog_call","operation":"acme:get","input":{},"pagination":{"maxPages":4294967296}}`},
		{"whitespace_idempotency_key", `{"kind":"catalog_call","operation":"acme:get","input":{},"idempotencyKey":"bad key"}`},
		{"empty_idempotency_key", `{"kind":"catalog_call","operation":"acme:get","input":{},"idempotencyKey":""}`},
		{"duplicate_keys", `{"kind":"catalog_call","operation":"acme:bad","operation":"acme:get","input":{}}`},
	}

	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseCatalogCallRequest([]byte(tc.raw))
			// Every malformed bridge payload must fail closed with ErrInvalidCatalogCall.
			if !errors.Is(err, ErrInvalidCatalogCall) {
				t.Fatalf("case %s: expected ErrInvalidCatalogCall, got %v", tc.name, err)
			}
		})
	}
}

// TestEnforceEntryHostIsolationAndStorage verifies per-entry allowlist enforcement, defensive copy, and opt-in storage.
func TestEnforceEntryHostIsolationAndStorage(t *testing.T) {
	ops := []string{"acme-billing:listInvoices"}
	entry := CapabilityEntryManifest{
		Idempotency:  CapabilityIdempotencyOff,
		InputSchema:  json.RawMessage(`{"type":"object"}`),
		OutputSchema: json.RawMessage(`{"type":"object"}`),
		Operations:   ops,
	}
	inner := &stubCatalogHost{}
	var observedViolation error
	host := EnforceEntryHost(entry, inner, WithEntryViolationHandler(func(err error) {
		observedViolation = err
	}))

	// Mutating the caller's operations slice after construction must never widen EntryHost authority.
	ops[0] = "acme-billing:createRefund"

	// Approved operation succeeds and delegates exact CatalogCallRequest to inner.
	resp, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"acme-billing:listInvoices","input":{"status":"open"}}`))
	if err != nil || string(resp) != `{"ok":true}` || len(inner.calls) != 1 {
		t.Fatalf("approved operation failed: resp=%s err=%v calls=%d", resp, err, len(inner.calls))
	}

	// Sibling/unapproved operation is hard-blocked before reaching inner.CallCatalog and never leaks the allowlist.
	_, err = host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"acme-billing:createRefund","input":{}}`))
	if !errors.Is(err, ErrCapabilityOperationForbidden) {
		t.Fatalf("expected ErrCapabilityOperationForbidden, got %v", err)
	}
	if strings.Contains(err.Error(), "listInvoices") || strings.Contains(err.Error(), "createRefund") {
		t.Fatalf("forbidden error leaked operation/allowlist details: %q", err.Error())
	}
	if len(inner.calls) != 1 {
		t.Fatalf("forbidden operation must never reach inner.CallCatalog: calls=%d", len(inner.calls))
	}
	if !errors.Is(host.Violation(), ErrCapabilityOperationForbidden) || !errors.Is(observedViolation, ErrCapabilityOperationForbidden) {
		t.Fatalf("violation not recorded properly: host=%v callback=%v", host.Violation(), observedViolation)
	}

	// Storage must fail closed by default when no CapabilityStorageHost was configured.
	if _, err := host.DBGet(context.Background()); !errors.Is(err, ErrCapabilityStorageDisabled) {
		t.Fatalf("expected ErrCapabilityStorageDisabled on DBGet, got %v", err)
	}
	if err := host.DBSet(context.Background(), json.RawMessage(`{"x":1}`)); !errors.Is(err, ErrCapabilityStorageDisabled) {
		t.Fatalf("expected ErrCapabilityStorageDisabled on DBSet, got %v", err)
	}

	// Explicit WithEntryStorage enables DBGet and DBSet cleanly.
	storage := &stubStorageHost{}
	hostWithStorage := EnforceEntryHost(entry, inner, WithEntryStorage(storage))
	// StorageEnabled must reflect explicit opt-in configuration accurately.
	if host.StorageEnabled() || !hostWithStorage.StorageEnabled() {
		t.Fatalf("unexpected StorageEnabled states: default=%v configured=%v", host.StorageEnabled(), hostWithStorage.StorageEnabled())
	}
	// AuthorizeFetch must validate payloads and enforce entry.Operations synchronously with zero calls to inner.
	if err := host.AuthorizeFetch(`{"kind":"catalog_call","operation":"acme-billing:listInvoices","input":{}}`); err != nil {
		t.Fatalf("AuthorizeFetch rejected approved operation: %v", err)
	}
	if err := host.AuthorizeFetch(`{"kind":"catalog_call","operation":"acme-billing:createRefund","input":{}}`); !errors.Is(err, ErrCapabilityOperationForbidden) {
		t.Fatalf("AuthorizeFetch expected ErrCapabilityOperationForbidden, got %v", err)
	}
	if err := hostWithStorage.DBSet(context.Background(), json.RawMessage(`{"count":2}`)); err != nil {
		t.Fatalf("DBSet with explicit storage failed: %v", err)
	}
	got, err := hostWithStorage.DBGet(context.Background())
	if err != nil || string(got) != `{"count":2}` {
		t.Fatalf("DBGet with explicit storage returned %s, err=%v", got, err)
	}
}

// TestValidateCapabilityEntryManifestRejectsOversizedSchemaAndLongTarget verifies in-memory manifest size and target bounds.
func TestValidateCapabilityEntryManifestRejectsOversizedSchemaAndLongTarget(t *testing.T) {
	oversizedSchema := json.RawMessage(`{"type":"object","description":"` + strings.Repeat("a", MaxManifestBytes) + `"}`)
	oversizedEntry := CapabilityEntryManifest{
		Idempotency:  CapabilityIdempotencyOn,
		InputSchema:  oversizedSchema,
		OutputSchema: json.RawMessage(`{"type":"object"}`),
		Operations:   []string{},
	}
	// In-memory entry validation must enforce MaxManifestBytes on schemas before parsing.
	if err := ValidateCapabilityEntryManifest("fn", oversizedEntry); !errors.Is(err, ErrInvalidCapabilityManifest) {
		t.Fatalf("expected ErrInvalidCapabilityManifest for oversized schema, got %v", err)
	}
	// Oversized numeric version pins on catalog targets must fail closed.
	if err := ValidateCatalogOperation("acme@" + strings.Repeat("1", 70) + ":get"); !errors.Is(err, ErrInvalidCatalogCall) {
		t.Fatalf("expected ErrInvalidCatalogCall for oversized version pin, got %v", err)
	}
}

// TestResolveRunControlBounds verifies safe defaults, narrowing, and fail-closed rejection of widened ceilings.
func TestResolveRunControlBounds(t *testing.T) {
	resolved, err := ResolveRunControl(RunControl{})
	// Zero RunControl must auto-generate valid CSPRNG determinism and Engine default ceilings.
	if err != nil {
		t.Fatalf("ResolveRunControl defaults failed: %v", err)
	}
	if !resolved.Determinism.Valid() || resolved.Timeout != WallTime || resolved.MaxHostCalls != MaxHostCalls || resolved.MaxParallel != MaxParallel || resolved.MaxMemoryBytes != MaxCapabilityMemoryBytes {
		t.Fatalf("unexpected defaults: %+v", resolved)
	}

	// Narrowing ceilings below Engine maxima must succeed.
	narrow, err := ResolveRunControl(RunControl{
		Determinism:    Determinism{StartedAtUnixMs: 1700000000123, RandomSeed: 7},
		Timeout:        2 * time.Second,
		MaxHostCalls:   4,
		MaxParallel:    2,
		MaxMemoryBytes: 16 << 20,
	})
	if err != nil || narrow.Timeout != 2*time.Second || narrow.MaxHostCalls != 4 || narrow.MaxParallel != 2 || narrow.MaxMemoryBytes != 16<<20 {
		t.Fatalf("narrow ResolveRunControl failed: %+v err=%v", narrow, err)
	}

	invalid := []RunControl{
		{Determinism: Determinism{RandomSeed: 42}}, // missing StartedAtUnixMs
		{Determinism: Determinism{StartedAtUnixMs: -1}},
		{Timeout: -1 * time.Second},
		{Timeout: WallTime + time.Millisecond},
		{MaxHostCalls: -1},
		{MaxHostCalls: MaxHostCalls + 1},
		{MaxParallel: -1},
		{MaxParallel: MaxParallel + 1},
		{MaxMemoryBytes: -1},
		{MaxMemoryBytes: MaxCapabilityMemoryBytes + 1},
	}
	for i, tc := range invalid {
		if _, err := ResolveRunControl(tc); err == nil {
			t.Fatalf("case %d (%+v): expected error for invalid RunControl", i, tc)
		}
	}
}

// TestParseCapabilityAppManifestOwnerTeam verifies optional app.ownerTeam parsing and fail-closed rejection of invalid values.
func TestParseCapabilityAppManifestOwnerTeam(t *testing.T) {
	baseEntry := `"fn":{"idempotency":"on","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["acme:get"]}`

	// Valid team slug parses cleanly into manifest.App.OwnerTeam.
	valid := `{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":"team-billing"},"entries":{` + baseEntry + `}}`
	manifest, err := ParseCapabilityAppManifest([]byte(valid))
	// Valid ownerTeam slugs must round-trip intact for Engine parity enforcement.
	if err != nil || manifest.App.OwnerTeam != "team-billing" {
		t.Fatalf("ParseCapabilityAppManifest valid ownerTeam = %+v, err=%v", manifest.App, err)
	}

	// Invalid ownerTeam shapes (null, blank, padded, whitespace, control chars, oversized, non-string) must fail closed.
	invalidCases := []string{
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":null},"entries":{` + baseEntry + `}}`,
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":""},"entries":{` + baseEntry + `}}`,
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":" team-billing"},"entries":{` + baseEntry + `}}`,
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":"team billing"},"entries":{` + baseEntry + `}}`,
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":123},"entries":{` + baseEntry + `}}`,
		`{"schemaVersion":1,"kind":"capability_app","app":{"name":"billing-ops","version":"1.0.0","ownerTeam":"` + strings.Repeat("a", maxSlugAndVersionChars+1) + `"},"entries":{` + baseEntry + `}}`,
	}
	for i, raw := range invalidCases {
		if _, err := ParseCapabilityAppManifest([]byte(raw)); !errors.Is(err, ErrInvalidCapabilityManifest) {
			t.Fatalf("case %d: expected ErrInvalidCapabilityManifest, got %v", i, err)
		}
	}
}

// TestValidateCatalogOperationScopedProviderTargets verifies plain and scoped `@<provider>/<slug>[@version]` targets
// across ValidateCatalogOperation, ParseCapabilityAppManifest, ParseCatalogCallRequest, and EnforceEntryHost.
func TestValidateCatalogOperationScopedProviderTargets(t *testing.T) {
	maxScoped := "@" + strings.Repeat("a", 63) + "/" + strings.Repeat("b", 63) + ":run"
	maxScopedPinned := "@" + strings.Repeat("a", 63) + "/" + strings.Repeat("b", 63) + "@1.2.3:run"
	validOps := []string{
		"stripe:GetWebhookEndpoints",
		"acme-billing:getInvoice",
		"acme-billing@1:getInvoice",
		"acme-billing@1.0.0:getInvoice",
		"@local/stripe:GetWebhookEndpoints",
		"@acme/billing@1:getInvoice",
		"@acme/billing@1.0.0:getInvoice",
		"@acme_1/billing.v2:run",
		"@a/b:op",
		maxScoped,
		maxScopedPinned,
	}
	for _, op := range validOps {
		// Every valid plain or scoped operation must satisfy ValidateCatalogOperation cleanly.
		if err := ValidateCatalogOperation(op); err != nil {
			t.Fatalf("ValidateCatalogOperation(%q) failed: %v", op, err)
		}
	}

	invalidOps := []string{
		"acme--billing:getInvoice",
		"@local/stripe--2:GetWebhookEndpoints",
		"@local--1/stripe:GetWebhookEndpoints",
		"@local/a..b:GetWebhookEndpoints",
		"@local/..:GetWebhookEndpoints",
		"@local:GetWebhookEndpoints",
		"@/stripe:GetWebhookEndpoints",
		"@local/:GetWebhookEndpoints",
		"@a/b/c:GetWebhookEndpoints",
		"@local/stripe@:GetWebhookEndpoints",
		"stripe@:GetWebhookEndpoints",
		"@@local/stripe:GetWebhookEndpoints",
		"@loc@al/stripe:GetWebhookEndpoints",
		"@acme/billing@1@2:getInvoice",
		"@acme/billing@1.0:getInvoice",
		"@acme/billing@v1.0.0:getInvoice",
		"@acme/billing@01:getInvoice",
		"@acme/billing@" + strings.Repeat("9", maxSlugAndVersionChars+1) + ":getInvoice",
		"@Local/stripe:GetWebhookEndpoints",
		"@local/Stripe:GetWebhookEndpoints",
		"@-local/stripe:GetWebhookEndpoints",
		"@local/-stripe:GetWebhookEndpoints",
		"@local/.stripe:GetWebhookEndpoints",
		"@local/stripe.:GetWebhookEndpoints",
		"@local/*:GetWebhookEndpoints",
		"@local/stripe:*",
		"@" + strings.Repeat("a", 64) + "/stripe:run",
		"@local/" + strings.Repeat("b", 64) + ":run",
	}
	for _, op := range invalidOps {
		// Every malformed scoped or plain operation must fail closed with ErrInvalidCatalogCall.
		if err := ValidateCatalogOperation(op); !errors.Is(err, ErrInvalidCatalogCall) {
			t.Fatalf("ValidateCatalogOperation(%q) err = %v, want ErrInvalidCatalogCall", op, err)
		}
	}

	// Verify ParseCapabilityAppManifest, ParseCatalogCallRequest, and EnforceEntryHost accept scoped targets end-to-end.
	scopedManifest := `{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": { "name": "stripe-ops", "version": "1.0.0" },
		"entries": {
			"listHooks": {
				"idempotency": "off",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": ["@local/stripe:GetWebhookEndpoints", "@acme/billing@1.0.0:getInvoice"]
			}
		}
	}`
	parsed, err := ParseCapabilityAppManifest([]byte(scopedManifest))
	// Scoped provider operations inside a v1 manifest must parse and sort deterministically.
	if err != nil {
		t.Fatalf("ParseCapabilityAppManifest(scoped) failed: %v", err)
	}
	entry := parsed.Entries["listHooks"]
	if len(entry.Operations) != 2 || entry.Operations[0] != "@acme/billing@1.0.0:getInvoice" || entry.Operations[1] != "@local/stripe:GetWebhookEndpoints" {
		t.Fatalf("unexpected scoped entry operations: %v", entry.Operations)
	}
	inner := &stubCatalogHost{}
	host := EnforceEntryHost(entry, inner)
	// Host bridge must admit approved scoped catalog_call payloads cleanly.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"@local/stripe:GetWebhookEndpoints","input":{}}`)); err != nil {
		t.Fatalf("EnforceEntryHost.Fetch(scoped) failed: %v", err)
	}
	if len(inner.calls) != 1 || inner.calls[0].Operation != "@local/stripe:GetWebhookEndpoints" {
		t.Fatalf("unexpected inner calls: %+v", inner.calls)
	}
}

// TestValidateCatalogOperationSlashOperationIDs verifies slash-separated OpenAPI operationIds are accepted
// across ValidateCatalogOperation, ParseCapabilityAppManifest, ParseCatalogCallRequest, and EnforceEntryHost,
// while path-traversal and malformed slash forms fail closed.
func TestValidateCatalogOperationSlashOperationIDs(t *testing.T) {
	validOps := []string{
		"@fused-2/github:repos/get",
		"@fused-2/github:pulls/create",
		"@fused-2/github:apps/list-installations-for-authenticated-user",
		"@fused-2/github:2fa/verify",
		"@fused-2/github@1.0.0:git/get-tree",
		"github:v1/repos/get",
		"@fused-2/github:repos/" + strings.Repeat("a", maxCatalogOpChars-len("repos/")),
	}
	for _, op := range validOps {
		// Every valid slash-separated operationId must satisfy ValidateCatalogOperation cleanly.
		if err := ValidateCatalogOperation(op); err != nil {
			t.Fatalf("ValidateCatalogOperation(%q) failed: %v", op, err)
		}
	}

	invalidOps := []string{
		"@fused-2/github:../escape",
		"@fused-2/github:repos/../escape",
		"@fused-2/github:repos/..",
		"@fused-2/github:repos/./get",
		"@fused-2/github:repos/.",
		"@fused-2/github:repos//get",
		"@fused-2/github:/leading",
		"@fused-2/github:trailing/",
		"@fused-2/github:repos/a..b",
		"@fused-2/github:_leading",
		"@fused-2/github:repos/" + strings.Repeat("a", maxCatalogOpChars-len("repos/")+1),
	}
	for _, op := range invalidOps {
		// Every path-traversal, empty-segment, leading/trailing slash, or oversized operationId must fail closed.
		if err := ValidateCatalogOperation(op); !errors.Is(err, ErrInvalidCatalogCall) {
			t.Fatalf("ValidateCatalogOperation(%q) err = %v, want ErrInvalidCatalogCall", op, err)
		}
	}

	// Verify ParseCapabilityAppManifest, ParseCatalogCallRequest, and EnforceEntryHost accept slash operationIds end-to-end.
	slashManifest := `{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": { "name": "github-ops", "version": "1.0.0" },
		"entries": {
			"inspectRepo": {
				"idempotency": "off",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": [
					"@fused-2/github:repos/get",
					"@fused-2/github:apps/list-installations-for-authenticated-user"
				]
			}
		}
	}`
	parsed, err := ParseCapabilityAppManifest([]byte(slashManifest))
	// Valid slash-separated operationIds inside a v1 manifest must parse and sort deterministically.
	if err != nil {
		t.Fatalf("ParseCapabilityAppManifest(slash) failed: %v", err)
	}
	entry := parsed.Entries["inspectRepo"]
	if len(entry.Operations) != 2 ||
		entry.Operations[0] != "@fused-2/github:apps/list-installations-for-authenticated-user" ||
		entry.Operations[1] != "@fused-2/github:repos/get" {
		t.Fatalf("unexpected slash entry operations: %v", entry.Operations)
	}
	inner := &stubCatalogHost{}
	host := EnforceEntryHost(entry, inner)
	// Host bridge must admit approved slash operationIds cleanly.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"@fused-2/github:repos/get","input":{"owner":"acme","repo":"app"}}`)); err != nil {
		t.Fatalf("EnforceEntryHost.Fetch(slash) failed: %v", err)
	}
	if len(inner.calls) != 1 || inner.calls[0].Operation != "@fused-2/github:repos/get" {
		t.Fatalf("unexpected inner calls: %+v", inner.calls)
	}
	// Host bridge must fail closed on malformed slash payloads before checking entry allowlists.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"@fused-2/github:repos//get","input":{}}`)); !errors.Is(err, ErrInvalidCatalogCall) {
		t.Fatalf("EnforceEntryHost.Fetch(double-slash) err = %v, want ErrInvalidCatalogCall", err)
	}
	// Manifests declaring malformed slash or traversal operationIds must fail closed.
	for _, badOp := range []string{"@fused-2/github:../escape", "@fused-2/github:repos//get", "@fused-2/github:/leading", "@fused-2/github:trailing/"} {
		badManifest := `{"schemaVersion":1,"kind":"capability_app","app":{"name":"github-ops","version":"1.0.0"},"entries":{"fn":{"idempotency":"off","inputSchema":{"type":"object"},"outputSchema":{"type":"object"},"operations":["` + badOp + `"]}}}`
		if _, err := ParseCapabilityAppManifest([]byte(badManifest)); !errors.Is(err, ErrInvalidCapabilityManifest) {
			t.Fatalf("ParseCapabilityAppManifest(%q) err = %v, want ErrInvalidCapabilityManifest", badOp, err)
		}
	}
}

// TestValidateCatalogOperationSurfaceQualifiedTargets verifies `/mcp` and `/a2a` surface-qualified catalog targets
// (with and without inline `@<version>` pins and `@<provider>/` scopes) across validation, manifests, and EntryHost.
func TestValidateCatalogOperationSurfaceQualifiedTargets(t *testing.T) {
	validOps := []string{
		"stripe/mcp:tool",
		"stripe/mcp@1:tool",
		"stripe/mcp@1.0.0:tool",
		"@local/stripe/mcp:tool",
		"@local/stripe/mcp@1:tool",
		"@local/stripe/mcp@1.0.0:tool",
		"agent/a2a:sendMessage",
		"agent/a2a@1.0.0:getTask",
		"@org/dispute-agent/a2a:cancelTask",
		"@org/dispute-agent/a2a@2:sendMessage",
	}
	for _, op := range validOps {
		// Valid surface-qualified MCP and A2A operations must satisfy ValidateCatalogOperation cleanly.
		if err := ValidateCatalogOperation(op); err != nil {
			t.Fatalf("ValidateCatalogOperation(%q) failed: %v", op, err)
		}
	}

	invalidOps := []string{
		"stripe/other:tool",
		"@local/stripe/other:tool",
		"stripe/mcp/extra:tool",
		"@local/stripe/mcp/extra:tool",
		"stripe@1.0.0/mcp:tool",
		"@local/stripe@1.0.0/mcp:tool",
		"stripe/mcp:*",
		"agent/a2a:*",
		"stripe/:tool",
		"/mcp:tool",
		"@local/stripe/:tool",
		"stripe/MCP:tool",
		"agent/A2A:sendMessage",
	}
	for _, op := range invalidOps {
		// Unknown surfaces, misordered version pins, wildcards, and uppercase surfaces must fail closed.
		if err := ValidateCatalogOperation(op); !errors.Is(err, ErrInvalidCatalogCall) {
			t.Fatalf("ValidateCatalogOperation(%q) err = %v, want ErrInvalidCatalogCall", op, err)
		}
	}

	// Verify ParseCapabilityAppManifest and EnforceEntryHost admit approved surface-qualified operations end-to-end.
	surfaceManifest := `{
		"schemaVersion": 1,
		"kind": "capability_app",
		"app": { "name": "support-ops", "version": "1.0.0" },
		"entries": {
			"triage": {
				"idempotency": "off",
				"inputSchema": { "type": "object" },
				"outputSchema": { "type": "object" },
				"operations": [
					"stripe/mcp@1.0.0:get_stripe_account_info",
					"@local/stripe/mcp@1.0.0:list_customers",
					"agent/a2a:sendMessage"
				]
			}
		}
	}`
	parsed, err := ParseCapabilityAppManifest([]byte(surfaceManifest))
	// Surface-qualified manifest operations must parse and sort deterministically.
	if err != nil {
		t.Fatalf("ParseCapabilityAppManifest(surface) failed: %v", err)
	}
	entry := parsed.Entries["triage"]
	if len(entry.Operations) != 3 ||
		entry.Operations[0] != "@local/stripe/mcp@1.0.0:list_customers" ||
		entry.Operations[1] != "agent/a2a:sendMessage" ||
		entry.Operations[2] != "stripe/mcp@1.0.0:get_stripe_account_info" {
		t.Fatalf("unexpected surface entry operations: %v", entry.Operations)
	}
	inner := &stubCatalogHost{}
	host := EnforceEntryHost(entry, inner)
	// Approved surface-qualified catalog_call payloads must pass EnforceEntryHost cleanly.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"stripe/mcp@1.0.0:get_stripe_account_info","input":{}}`)); err != nil {
		t.Fatalf("EnforceEntryHost.Fetch(surface mcp) failed: %v", err)
	}
	// Unknown surfaces must fail closed with ErrInvalidCatalogCall before checking entry allowlists.
	if _, err := host.Fetch(context.Background(), json.RawMessage(`{"kind":"catalog_call","operation":"stripe/other:tool","input":{}}`)); !errors.Is(err, ErrInvalidCatalogCall) {
		t.Fatalf("EnforceEntryHost.Fetch(unknown surface) err = %v, want ErrInvalidCatalogCall", err)
	}
}
