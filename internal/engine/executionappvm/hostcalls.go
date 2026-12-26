package executionappvm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
)

// ExecuteHostFetch validates fetch input, invokes the trusted host, and projects only safe JSON or error messages.
func ExecuteHostFetch(ctx context.Context, host Host, raw string) (string, error) {
	// Provider input remains bounded and syntactically valid JSON before the Engine dispatcher sees it.
	if len(raw) > MaxInputBytes || !json.Valid([]byte(raw)) {
		return "", errors.New("workspace operation input is invalid")
	}
	value, err := host.Fetch(ctx, json.RawMessage(raw))
	// Typed operation messages are already separated from raw provider bodies by the trusted host.
	if message := OperationErrorMessage(err); message != "" {
		return "", &OperationError{Message: message}
	}
	// Missing bucket credential guidance stays visible so authored apps can surface actionable recovery hints.
	if err != nil && strings.HasPrefix(err.Error(), "bucket_credentials_missing:") {
		return "", errors.New(BoundDiagnostic(err.Error()))
	}
	// Reject failed, oversized, or non-JSON provider responses before returning them into the sandbox.
	if err != nil || len(value) > MaxOutputBytes || !json.Valid(value) {
		return "", errors.New("workspace operation failed")
	}
	return string(value), nil
}

// ExecuteHostDBGet reads the execution document while preserving errors and enforcing bounded JSON.
func ExecuteHostDBGet(ctx context.Context, host Host) (string, error) {
	value, err := host.DBGet(ctx)
	// Represent unset execution documents as JSON null only when the read itself succeeded.
	if len(value) == 0 && err == nil {
		return "null", nil
	}
	// Enforce the shared 512 KiB document cap, error visibility, and JSON validity on reads.
	if err != nil || len(value) > MaxDataBytes || !json.Valid(value) {
		return "", errors.New("execution data read failed")
	}
	return string(value), nil
}

// ExecuteHostDBSet validates the document bound and JSON syntax before delegating persistence to the trusted host.
func ExecuteHostDBSet(ctx context.Context, host Host, raw string) error {
	// Enforce the shared 512 KiB document cap before durable storage checks it again.
	if len(raw) > MaxDataBytes || !json.Valid([]byte(raw)) {
		return errors.New("execution data exceeds its limit or is invalid")
	}
	// Surface storage failures as generic rejections without leaking internal database errors.
	if err := host.DBSet(ctx, json.RawMessage(raw)); err != nil {
		return errors.New("execution data write failed")
	}
	return nil
}
