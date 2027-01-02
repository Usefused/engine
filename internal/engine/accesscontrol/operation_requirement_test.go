package accesscontrol

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

// TestValidateOperationRequirement verifies typed per-operation validation rules
// while keeping them distinct from coarse service.consume UUID requirements.
func TestValidateOperationRequirement(t *testing.T) {
	serviceID := uuid.New()
	versionID := uuid.New()
	nilUUID := uuid.Nil

	valid := OperationRequirement{
		ServiceID:          serviceID,
		ServiceVersionID:   &versionID,
		StableOperationKey: "rest:POST:/v1/charges",
		EntryID:            "createCharge",
		OperationID:        "op_stripe_create_charge",
		SourceSpan:         "src/app.ts:12:3",
	}

	// Valid pinned and unpinned operation requirements must both pass.
	if err := ValidateOperationRequirement(valid); err != nil {
		t.Fatalf("expected valid pinned requirement, got %v", err)
	}
	unpinned := valid
	unpinned.ServiceVersionID = nil
	if err := ValidateOperationRequirement(unpinned); err != nil {
		t.Fatalf("expected valid unpinned requirement, got %v", err)
	}

	cases := []struct {
		name string
		req  OperationRequirement
	}{
		{name: "missing_service_id", req: OperationRequirement{StableOperationKey: "rest:GET:/v1/items", EntryID: "e", OperationID: "op"}},
		{name: "nil_version_pointer", req: OperationRequirement{ServiceID: serviceID, ServiceVersionID: &nilUUID, StableOperationKey: "rest:GET:/v1/items", EntryID: "e", OperationID: "op"}},
		{name: "missing_entry_id", req: OperationRequirement{ServiceID: serviceID, StableOperationKey: "rest:GET:/v1/items", EntryID: "  ", OperationID: "op"}},
		{name: "missing_operation_id", req: OperationRequirement{ServiceID: serviceID, StableOperationKey: "rest:GET:/v1/items", EntryID: "e", OperationID: ""}},
		{name: "invalid_stable_key", req: OperationRequirement{ServiceID: serviceID, StableOperationKey: "not a valid key", EntryID: "e", OperationID: "op"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOperationRequirement(tc.req)
			// Every invalid case must wrap ErrInvalidRequirement so callers classify policy errors uniformly.
			if !errors.Is(err, ErrInvalidRequirement) {
				t.Fatalf("expected ErrInvalidRequirement for %s, got %v", tc.name, err)
			}
		})
	}
}

// TestValidateOperationRequirements confirms batch validation rejects any malformed element
// and accepts empty slices for entries without provider operation pins.
func TestValidateOperationRequirements(t *testing.T) {
	// Empty slices are valid for entries that invoke no provider operations.
	if err := ValidateOperationRequirements(nil); err != nil {
		t.Fatalf("expected nil slice valid, got %v", err)
	}
	serviceID := uuid.New()
	reqs := []OperationRequirement{
		{ServiceID: serviceID, StableOperationKey: "rest:GET:/v1/a", EntryID: "e1", OperationID: "op1"},
		{ServiceID: serviceID, StableOperationKey: "bad", EntryID: "e2", OperationID: "op2"},
	}
	err := ValidateOperationRequirements(reqs)
	// Batch validation must surface the underlying ErrInvalidRequirement sentinel.
	if !errors.Is(err, ErrInvalidRequirement) {
		t.Fatalf("expected ErrInvalidRequirement for batch with invalid item, got %v", err)
	}
}
