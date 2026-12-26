package executionappvm

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/dop251/goja"
)

// InspectInProcess evaluates declarations only inside the already-confined worker.
func InspectInProcess(ctx context.Context, bundle []byte) (json.RawMessage, error) {
	program, err := compileCapabilityBundle(bundle)
	// Invalid source never reaches declaration evaluation or acquires a host bridge.
	if err != nil {
		return nil, errors.New("capability bundle is invalid")
	}
	return inspectCapabilityProgram(ctx, program)
}

// inspectCapabilityProgram validates the exact cached bytecode in a disposable runtime without host authority.
func inspectCapabilityProgram(ctx context.Context, program *goja.Program) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	vm, stopInterrupt := newBoundedRuntime(ctx, "capability declaration timed out")
	defer stopInterrupt()
	// Capture pristine JS intrinsics before untrusted bundle top-level code executes.
	inspectFn, _, err := captureCapabilityBootstrap(vm)
	if err != nil {
		return nil, errors.New("capability declaration evaluation failed")
	}
	// No __fusedHost or Node objects exist here, so top-level code cannot reach provider or DB effects.
	if _, err := vm.RunProgram(program); err != nil {
		return nil, errors.New("capability declaration evaluation failed")
	}
	// Invoke the pre-captured v2 inspector so bundle overrides cannot bypass validation or manifest serialization.
	return validateAndReadUnifiedAppManifest(inspectFn)
}

// validateAndReadUnifiedAppManifest executes the pre-captured v2 inspector and bounds the returned JSON manifest.
func validateAndReadUnifiedAppManifest(inspectFn goja.Callable) (json.RawMessage, error) {
	value, err := inspectFn(goja.Undefined())
	// A manifest without matching v2 entry declarations and valid exports cannot be attached to an app version.
	if err != nil || goja.IsUndefined(value) || goja.IsNull(value) {
		return nil, errors.New("unified app declaration is invalid")
	}
	manifest := []byte(value.String())
	// Manifest bytes are bounded by MaxOutputBytes independently of the compiled source size.
	if len(manifest) == 0 || len(manifest) > MaxOutputBytes || !json.Valid(manifest) {
		return nil, errors.New("capability manifest is invalid")
	}
	return manifest, nil
}
