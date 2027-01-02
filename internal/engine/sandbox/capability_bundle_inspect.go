package sandbox

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// maxCapabilityBundleBytes bounds compiled Capability App bundles admitted for WASM inspection.
const maxCapabilityBundleBytes = 2 << 20

// InspectCapabilityApp evaluates a v1 Capability App bundle inside QuickJS WASM and returns its validated manifest.
func InspectCapabilityApp(ctx context.Context, bundle []byte) (executionappvm.CapabilityAppManifest, error) {
	// Source size is bounded before allocating guest linear memory.
	if len(bundle) == 0 || len(bundle) > maxCapabilityBundleBytes {
		return executionappvm.CapabilityAppManifest{}, errors.New("capability bundle is invalid")
	}
	manifest, _, err := runCapabilityInspect(ctx, bundle)
	return manifest, err
}

// InspectCapabilityBundle evaluates a v1 Capability App bundle inside QuickJS WASM and returns its validated manifest JSON.
func InspectCapabilityBundle(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	// Source size is bounded before allocating guest linear memory.
	if len(bundle) == 0 || len(bundle) > maxCapabilityBundleBytes {
		return nil, errors.New("capability bundle is invalid")
	}
	_, raw, err := runCapabilityInspect(ctx, bundle)
	return raw, err
}
