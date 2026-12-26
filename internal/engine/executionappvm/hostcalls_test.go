package executionappvm

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
)

type stubHost struct {
	fetchVal json.RawMessage
	fetchErr error
	dbVal    json.RawMessage
	dbErr    error
	dbSetErr error
}

// Fetch returns configured fixture data for host-call helper tests.
func (h stubHost) Fetch(context.Context, json.RawMessage) (json.RawMessage, error) {
	return h.fetchVal, h.fetchErr
}

// DBGet returns configured fixture data for host-call helper tests.
func (h stubHost) DBGet(context.Context) (json.RawMessage, error) {
	return h.dbVal, h.dbErr
}

// DBSet returns configured error status for host-call helper tests.
func (h stubHost) DBSet(context.Context, json.RawMessage) error {
	return h.dbSetErr
}

// TestExecuteHostDBGetPreservesError verifies empty payloads never mask storage errors as JSON null.
func TestExecuteHostDBGetPreservesError(t *testing.T) {
	// An empty read with nil error represents an unset execution document.
	got, err := ExecuteHostDBGet(context.Background(), stubHost{})
	if err != nil || got != "null" {
		t.Fatalf("expected unset dbGet to return null, got %q err=%v", got, err)
	}
	// An empty read paired with an error must reject instead of returning "null".
	if got, err = ExecuteHostDBGet(context.Background(), stubHost{dbErr: errors.New("secret sql error")}); err == nil || err.Error() != "execution data read failed" {
		t.Fatalf("expected generic read error, got %q err=%v", got, err)
	}
}

// TestExecuteHostFetchAndDBSetProjections verifies shared bounds and error projection rules.
func TestExecuteHostFetchAndDBSetProjections(t *testing.T) {
	// Typed OperationErrors survive intact for JS Error projection.
	_, err := ExecuteHostFetch(context.Background(), stubHost{fetchErr: &OperationError{Message: "rate limited"}}, `{}`)
	if OperationErrorMessage(err) != "rate limited" {
		t.Fatalf("expected OperationError projection, got %#v", err)
	}
	// Credential guidance prefixes survive so apps can surface recovery hints.
	_, err = ExecuteHostFetch(context.Background(), stubHost{fetchErr: errors.New("bucket_credentials_missing: slack")}, `{}`)
	if err == nil || err.Error() != "bucket_credentials_missing: slack" {
		t.Fatalf("expected credential error projection, got %v", err)
	}
	// Invalid DBSet JSON fails before calling the trusted storage host.
	if err = ExecuteHostDBSet(context.Background(), stubHost{}, `{bad`); err == nil || err.Error() != "execution data exceeds its limit or is invalid" {
		t.Fatalf("expected invalid dbSet rejection, got %v", err)
	}
}
