package sandbox

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/engine/executionappvm"
)

// TestCapabilityPrivateDiagnosticFrame verifies the WASM runtime preserves private diagnostics without exposing them through ordinary errors.
func TestCapabilityPrivateDiagnosticFrame(t *testing.T) {
	sourceMap := base64.StdEncoding.EncodeToString([]byte(`{"version":3,"sources":["unified-app.ts"],"names":[],"mappings":"AAiBA;AAAA"}`))
	bundle := `globalThis.FusedUnifiedApp={entries:{execute:{input:{parse(v){return v}},output:{parse(v){return v}},execute:async()=>{throw new Error("private exception")}}},exports:{execute:"execute"}};` + "\n//# sourceMappingURL=data:application/json;base64," + sourceMap
	_, err := RunCapabilityScript(context.Background(), []byte(bundle), "execute", json.RawMessage(`{}`), &capabilityScriptTestHost{})
	detail := executionappvm.PrivateDiagnostic(err)
	// Error() can pass through logs and caller adapters without revealing private frames or messages.
	if detail == nil || !strings.Contains(detail.Message, "private exception") || !strings.Contains(detail.Stack, "unified-app.ts:18") || strings.Contains(err.Error(), "private") {
		t.Fatalf("lost or disclosed worker diagnostic: %#v %v", detail, err)
	}
}
