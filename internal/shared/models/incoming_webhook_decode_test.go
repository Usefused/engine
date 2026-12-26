package models

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Usefused/engine/internal/shared/webhooklifecycle"
)

// TestIncomingWebhookConfigDecodesLifecycleStrictly ensures Engine's custom
// IncomingWebhookConfig unmarshaler preserves lifecycle contracts, rejects
// unknown nested lifecycle fields, and continues blocking plaintext signing_secret.
func TestIncomingWebhookConfigDecodesLifecycleStrictly(t *testing.T) {
	fixturePath := filepath.Join("..", "..", "..", "..", "contract-fixtures", "webhooklifecycle", "v1_googledrive.json")
	lifecycleJSON, err := os.ReadFile(fixturePath)
	// Fail loudly if the frozen Google Drive lifecycle fixture is unavailable.
	if err != nil {
		t.Fatalf("read lifecycle fixture: %v", err)
	}

	validPayload := []byte(`{"auth_type":"none","lifecycle":` + string(lifecycleJSON) + `}`)
	var cfg IncomingWebhookConfig
	// Valid incoming webhook JSON must decode and validate the nested lifecycle contract.
	if err := json.Unmarshal(validPayload, &cfg); err != nil {
		t.Fatalf("unmarshal valid incoming webhook config: %v", err)
	}
	if cfg.Lifecycle == nil || cfg.Lifecycle.Scope != webhooklifecycle.ScopeConnection {
		t.Fatalf("decoded lifecycle = %#v, want connection-scoped contract", cfg.Lifecycle)
	}
	if err := webhooklifecycle.NormalizeAndValidate(cfg.Lifecycle); err != nil {
		t.Fatalf("validate decoded lifecycle: %v", err)
	}

	// Unknown fields nested inside lifecycle must still fail closed via webhooklifecycle.Config.UnmarshalJSON.
	unknownFieldPayload := []byte(`{"auth_type":"none","lifecycle":{"version":1,"scope":"workspace","register":{"operation_id":"op"},"unexpected":true}}`)
	var badCfg IncomingWebhookConfig
	if err := json.Unmarshal(unknownFieldPayload, &badCfg); err == nil {
		t.Fatal("expected error for unknown field inside lifecycle")
	}

	// Plaintext signing_secret must remain rejected even when lifecycle is present.
	secretPayload := []byte(`{"auth_type":"none","signing_secret":"whsec_plaintext","lifecycle":` + string(lifecycleJSON) + `}`)
	var secretCfg IncomingWebhookConfig
	if err := json.Unmarshal(secretPayload, &secretCfg); err == nil {
		t.Fatal("expected error for plaintext signing_secret")
	}
}
