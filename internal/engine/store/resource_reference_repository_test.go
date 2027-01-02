package store

import (
	"errors"
	"testing"

	"github.com/google/uuid"
)

func TestResourceReferenceValidation(t *testing.T) {
	if err := validateResourceReferenceQuery(ResourceReferenceQuery{Kind: ReferenceBucket, Value: "company"}); err != nil {
		t.Fatalf("validate bucket reference: %v", err)
	}
	if err := validateResourceReferenceQuery(ResourceReferenceQuery{Kind: ReferenceCredential, Value: "laptop"}); !errors.Is(err, ErrResourceReferenceNotFound) {
		t.Fatalf("credential without parent error = %v", err)
	}
	if err := validateResourceReferenceQuery(ResourceReferenceQuery{Kind: ReferenceCredential, Value: "laptop", ParentID: uuid.New()}); err != nil {
		t.Fatalf("validate bounded credential reference: %v", err)
	}
	if err := validateResourceReferenceQuery(ResourceReferenceQuery{Kind: ReferenceApp, Value: "support", AppKind: "unified_app"}); err != nil {
		t.Fatalf("validate Capability App reference: %v", err)
	}
	for _, retired := range []AppKind{"sdk", "mcp", "webhook"} {
		if err := validateResourceReferenceQuery(ResourceReferenceQuery{Kind: ReferenceApp, Value: "support", AppKind: retired}); !errors.Is(err, ErrResourceReferenceNotFound) {
			t.Fatalf("unsupported app namespace %q error = %v", retired, err)
		}
	}
}
