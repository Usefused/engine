package sandbox

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// InspectCapabilityBundle evaluates declarations inside the QuickJS WASM sandbox.
func InspectCapabilityBundle(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	// Source size is bounded before allocating guest linear memory.
	if len(bundle) == 0 || len(bundle) > maxCapabilityBundleBytes {
		return nil, errors.New("capability bundle is invalid")
	}
	return runCapabilityInspect(ctx, bundle)
}

// inspectCapabilityBundleInProcess exposes the same Goja inspector to package tests.
func inspectCapabilityBundleInProcess(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	return executionappvm.InspectInProcess(ctx, bundle)
}
