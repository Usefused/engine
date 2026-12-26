package webhooklifecycle

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Usefused/engine/internal/shared/signaturepolicy"
	"gopkg.in/yaml.v3"
)

// TestFrozenFixturesValidateAndRoundTrip verifies every frozen provider-neutral
// lifecycle contract fixture decodes strictly, validates cleanly, and round-trips
// through JSON and YAML without drift.
func TestFrozenFixturesValidateAndRoundTrip(t *testing.T) {
	fixtures := []struct {
		file       string
		operations []string
	}{
		{
			file: "v1_googledrive.json",
			operations: []string{
				"drive.changes.getStartPageToken",
				"drive.changes.watch",
				"drive.channels.stop",
				"drive.changes.list",
			},
		},
		{
			file: "v1_stripe.json",
			operations: []string{
				"PostWebhookEndpoints",
				"DeleteWebhookEndpointsWebhookEndpoint",
			},
		},
		{
			file: "v1_msgraph.json",
			operations: []string{
				"subscriptions.create",
				"subscriptions.update",
				"subscriptions.delete",
			},
		},
	}

	for _, fixture := range fixtures {
		t.Run(fixture.file, func(t *testing.T) {
			payload := readFixtureBytes(t, fixture.file)
			var cfg Config
			// Strict JSON decoding must accept every frozen fixture without unknown fields.
			if err := json.Unmarshal(payload, &cfg); err != nil {
				t.Fatalf("unmarshal %s: %v", fixture.file, err)
			}
			// Authoritative contract validation must pass when all pinned operations exist.
			if err := NormalizeAndValidateWithContract(&cfg, NewContract(fixture.operations)); err != nil {
				t.Fatalf("NormalizeAndValidateWithContract(%s): %v", fixture.file, err)
			}
			reencoded, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("marshal %s: %v", fixture.file, err)
			}
			assertSemanticJSONEqual(t, reencoded, payload)
			assertYAMLRoundTrip(t, cfg)
		})
	}
}

// TestUnmarshalJSONRejectsUnknownAndTrailingData enforces the closed JSON contract.
func TestUnmarshalJSONRejectsUnknownAndTrailingData(t *testing.T) {
	cases := []struct {
		name    string
		payload string
	}{
		{
			name:    "unknown top-level field",
			payload: `{"version":1,"scope":"workspace","register":{"operation_id":"op"},"unknown_field":true}`,
		},
		{
			name:    "unknown nested step field",
			payload: `{"version":1,"scope":"workspace","register":{"operation_id":"op","raw_url":"https://evil.test"}}`,
		},
		{
			name:    "trailing second JSON object",
			payload: `{"version":1,"scope":"workspace","register":{"operation_id":"op"}} {"extra":1}`,
		},
		{
			name:    "malformed trailing garbage",
			payload: `{"version":1,"scope":"workspace","register":{"operation_id":"op"}} trailing`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			// Strict unmarshaling must fail closed on every non-canonical payload.
			if err := json.Unmarshal([]byte(tc.payload), &cfg); err == nil {
				t.Fatalf("expected strict JSON decode error for %s", tc.name)
			}
		})
	}

	// Trailing whitespace alone is harmless JSON formatting and must remain accepted.
	var okCfg Config
	if err := json.Unmarshal([]byte(`{"version":1,"scope":"workspace","register":{"operation_id":"op"}}   `+"\n"), &okCfg); err != nil {
		t.Fatalf("unexpected error with trailing whitespace: %v", err)
	}
}

// TestParseExpressionClosedGrammar verifies allowed webhook/resource references
// and rejects arbitrary templates, env lookups, and unsupported references.
func TestParseExpressionClosedGrammar(t *testing.T) {
	valid := []struct {
		input string
		want  Expression
	}{
		{input: "web_hook", want: Expression{Kind: SourceLiteral, Raw: "web_hook"}},
		{input: "nextPageToken,changes(fileId,file(name))", want: Expression{Kind: SourceLiteral, Raw: "nextPageToken,changes(fileId,file(name))"}},
		{input: "${webhook.callback_url}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.callback_url}", Field: WebhookFieldCallbackURL}},
		{input: "${webhook.channel_id}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.channel_id}", Field: WebhookFieldChannelID}},
		{input: "${webhook.channel_token}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.channel_token}", Field: WebhookFieldChannelToken}},
		{input: "${webhook.remote_id}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.remote_id}", Field: WebhookFieldRemoteID}},
		{input: "${webhook.resource_id}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.resource_id}", Field: WebhookFieldResourceID}},
		{input: "${webhook.events}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.events}", Field: WebhookFieldEvents}},
		{input: "${webhook.ttl_seconds}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.ttl_seconds}", Field: WebhookFieldTTLSeconds}},
		{input: "${webhook.expires_at_ms}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.expires_at_ms}", Field: WebhookFieldExpiresAtMs}},
		{input: "${webhook.expires_at_rfc3339}", want: Expression{Kind: SourceWebhook, Raw: "${webhook.expires_at_rfc3339}", Field: WebhookFieldExpiresAtRFC3339}},
		{input: "${webhook.params.supportsAllDrives}", want: Expression{Kind: SourceWebhookParam, Raw: "${webhook.params.supportsAllDrives}", Key: "supportsAllDrives"}},
		{input: "${webhook.state.page_token}", want: Expression{Kind: SourceWebhookState, Raw: "${webhook.state.page_token}", Key: "page_token"}},
		{input: "${resource.provider_resource_id}", want: Expression{Kind: SourceConnectionResource, Raw: "${resource.provider_resource_id}", SourcePath: "provider_resource_id"}},
		{input: "${resource.base_url}", want: Expression{Kind: SourceConnectionResource, Raw: "${resource.base_url}", SourcePath: "base_url"}},
		{input: "${resource.metadata.tenant_id}", want: Expression{Kind: SourceConnectionResource, Raw: "${resource.metadata.tenant_id}", SourcePath: "metadata.tenant_id"}},
	}
	for _, tc := range valid {
		got, err := ParseExpression(tc.input)
		// Every allowlisted reference and plain literal must classify accurately.
		if err != nil {
			t.Fatalf("ParseExpression(%q) unexpected error: %v", tc.input, err)
		}
		if got != tc.want {
			t.Fatalf("ParseExpression(%q) = %+v, want %+v", tc.input, got, tc.want)
		}
	}

	invalid := []string{
		"${webhook.signing_secret}",
		"${webhook.unknown}",
		"${webhook.params.}",
		"${webhook.params.123bad}",
		"${webhook.state.bad key}",
		"${resource.secret}",
		"${resource.metadata.}",
		"${bucket.secret.key}",
		"${env.API_KEY}",
		"${}",
		"prefix ${webhook.callback_url}",
		"${webhook.callback_url}/suffix",
		"${webhook.channel_id}${webhook.channel_token}",
		"$API_KEY",
		"Bearer $TOKEN",
		"$",
	}
	for _, input := range invalid {
		// Malformed templates and unsupported references must fail closed.
		if _, err := ParseExpression(input); err == nil {
			t.Fatalf("ParseExpression(%q) succeeded, expected error", input)
		}
	}
}

// TestIsWebhookSigningSecretRef verifies dynamic signing secret placeholder matching.
func TestIsWebhookSigningSecretRef(t *testing.T) {
	// Exact and whitespace-trimmed placeholders select the dynamic lifecycle secret.
	if !IsWebhookSigningSecretRef(WebhookSigningSecretPlaceholder) {
		t.Fatal("expected WebhookSigningSecretPlaceholder to match")
	}
	if !IsWebhookSigningSecretRef("  ${webhook.signing_secret}  ") {
		t.Fatal("expected padded WebhookSigningSecretPlaceholder to match")
	}
	// Static bucket refs and the manual ${webhook.secret} placeholder must remain distinct.
	for _, nonMatch := range []string{"${webhook.secret}", "${bucket.secret.key}", "whsec_literal", ""} {
		if IsWebhookSigningSecretRef(nonMatch) {
			t.Fatalf("IsWebhookSigningSecretRef(%q) = true, want false", nonMatch)
		}
	}
}

// TestNormalizeAppliesDefaultsAndCanonicalization verifies casing normalization,
// dynamic tag trimming, and recreate/hydrate defaults without mutating literal strings.
func TestNormalizeAppliesDefaultsAndCanonicalization(t *testing.T) {
	cfg := Config{
		Version: Version,
		Scope:   " CONNECTION ",
		Inputs: []InputField{
			{Name: " driveId ", Type: " STRING ", Description: " Drive ID ", Enum: []string{" a ", " b "}},
		},
		Verify: &VerifyConfig{
			Mode:         " CHANNEL_TOKEN ",
			ChannelID:    &signaturepolicy.ValueSource{Location: " HEADER ", Name: " X-Channel-ID "},
			ChannelToken: &signaturepolicy.ValueSource{Location: " HEADER ", Name: " X-Channel-Token "},
			IgnoreEvents: []string{" sync "},
		},
		Register: OperationStep{
			OperationID: " drive.watch ",
			Bindings: []ParameterBinding{
				{Location: " BODY ", Name: " id ", Value: "  ${webhook.channel_id}  "},
				{Location: " BODY ", Name: " token ", Value: "  ${webhook.channel_token}  "},
				{Location: " BODY ", Name: " label ", Value: "  keep spaces  "},
			},
			Extract: &ResponseExtract{
				RemoteIDPath:    " id ",
				ExpiresAtPath:   " expiration ",
				ExpiresAtFormat: " UNIX_MILLIS ",
				StatePaths:      map[string]string{" page_token ": " startPageToken "},
			},
		},
		Renewal: &RenewalConfig{
			Strategy:            " RECREATE ",
			RequestedTTLSeconds: 3600,
			RenewBeforeSeconds:  600,
		},
		Hydrate: &HydrateConfig{
			Step:         OperationStep{OperationID: " drive.changes.list "},
			ItemsPath:    " changes ",
			DeliveryMode: " FAN_OUT ",
		},
	}

	if err := NormalizeAndValidate(&cfg); err != nil {
		t.Fatalf("NormalizeAndValidate: %v", err)
	}
	// Verify enum canonicalization and defaults applied by Normalize.
	if cfg.Scope != ScopeConnection || cfg.Verify.Mode != VerifyChannelToken || cfg.Renewal.Strategy != RenewalRecreate {
		t.Fatalf("enums not normalized: scope=%q verify=%q renewal=%q", cfg.Scope, cfg.Verify.Mode, cfg.Renewal.Strategy)
	}
	if cfg.Renewal.GraceWindowSeconds != DefaultGraceWindowSeconds {
		t.Fatalf("grace_window_seconds = %d, want %d", cfg.Renewal.GraceWindowSeconds, DefaultGraceWindowSeconds)
	}
	if cfg.Hydrate.MaxPagesPerPing != DefaultMaxPagesPerPing {
		t.Fatalf("max_pages_per_ping = %d, want %d", cfg.Hydrate.MaxPagesPerPing, DefaultMaxPagesPerPing)
	}
	if cfg.Register.Bindings[0].Value != "${webhook.channel_id}" {
		t.Fatalf("dynamic tag not trimmed: %#v", cfg.Register.Bindings[0].Value)
	}
	// Plain literals must preserve exact whitespace bytes.
	if cfg.Register.Bindings[2].Value != "  keep spaces  " {
		t.Fatalf("literal whitespace altered: %#v", cfg.Register.Bindings[2].Value)
	}
	if cfg.Register.Extract.StatePaths["page_token"] != "startPageToken" {
		t.Fatalf("state_paths not normalized: %#v", cfg.Register.Extract.StatePaths)
	}
}

// TestValidationErrors exercises every invariant documented in Section 3.3.
func TestValidationErrors(t *testing.T) {
	// Nil config represents manual webhook handling and must be accepted.
	if err := NormalizeAndValidate(nil); err != nil {
		t.Fatalf("nil config error: %v", err)
	}

	cases := []struct {
		name    string
		fixture string
		mutate  func(*Config)
		wantErr string
	}{
		{
			name:    "unsupported version",
			fixture: "v1_stripe.json",
			mutate:  func(c *Config) { c.Version = 2 },
			wantErr: "version must be 1",
		},
		{
			name:    "unsupported scope",
			fixture: "v1_stripe.json",
			mutate:  func(c *Config) { c.Scope = "tenant" },
			wantErr: "scope",
		},
		{
			name:    "more than two prepare steps",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Prepare = []OperationStep{
					{OperationID: "step1"},
					{OperationID: "step2"},
					{OperationID: "step3"},
				}
			},
			wantErr: "at most 2 steps",
		},
		{
			name:    "resource expression forbidden on workspace scope",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Bindings = append(c.Register.Bindings, ParameterBinding{
					Location: BindingLocationHeader,
					Name:     "X-Resource-ID",
					Value:    "${resource.provider_resource_id}",
				})
			},
			wantErr: "cannot reference ${resource.*}",
		},
		{
			name:    "channel_token missing channel_id source",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Verify.ChannelID = nil },
			wantErr: "requires both channel_id and channel_token",
		},
		{
			name:    "channel_token missing channel_token source",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Verify.ChannelToken = nil },
			wantErr: "requires both channel_id and channel_token",
		},
		{
			name:    "channel_token missing channel_id register binding",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				for i := range c.Register.Bindings {
					if c.Register.Bindings[i].Value == "${webhook.channel_id}" {
						c.Register.Bindings[i].Value = "static_id"
					}
				}
			},
			wantErr: "requires register bindings for both ${webhook.channel_id} and ${webhook.channel_token}",
		},
		{
			name:    "channel_token missing channel_token register binding",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				for i := range c.Register.Bindings {
					if c.Register.Bindings[i].Value == "${webhook.channel_token}" {
						c.Register.Bindings[i].Value = "static_token"
					}
				}
			},
			wantErr: "requires register bindings for both ${webhook.channel_id} and ${webhook.channel_token}",
		},
		{
			name:    "inherited verify forbids channel_id selector",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Verify.ChannelID = &signaturepolicy.ValueSource{Location: signaturepolicy.ValueLocation("header"), Name: "X-Channel-ID"}
			},
			wantErr: "cannot set channel_id",
		},
		{
			name:    "patch renewal requires renew_step",
			fixture: "v1_msgraph.json",
			mutate:  func(c *Config) { c.Renewal.RenewStep = nil },
			wantErr: "requires renew_step",
		},
		{
			name:    "patch renewal forbids grace_window_seconds",
			fixture: "v1_msgraph.json",
			mutate:  func(c *Config) { c.Renewal.GraceWindowSeconds = 60 },
			wantErr: "cannot set grace_window_seconds",
		},
		{
			name:    "recreate renewal forbids renew_step",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Renewal.RenewStep = &OperationStep{OperationID: "drive.changes.watch"}
			},
			wantErr: "forbids renew_step",
		},
		{
			name:    "recreate grace window below minimum",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Renewal.GraceWindowSeconds = 29 },
			wantErr: "grace_window_seconds",
		},
		{
			name:    "recreate grace window above maximum",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Renewal.GraceWindowSeconds = 3601 },
			wantErr: "grace_window_seconds",
		},
		{
			name:    "requested_ttl_seconds below minimum",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Renewal.RequestedTTLSeconds = 299
				c.Renewal.RenewBeforeSeconds = 60
			},
			wantErr: "requested_ttl_seconds",
		},
		{
			name:    "requested_ttl_seconds above maximum",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Renewal.RequestedTTLSeconds = MaxTTLSeconds + 1 },
			wantErr: "requested_ttl_seconds",
		},
		{
			name:    "renew_before_seconds not strictly positive",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Renewal.RenewBeforeSeconds = 0 },
			wantErr: "renew_before_seconds",
		},
		{
			name:    "renew_before_seconds not less than min TTL",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Renewal.RequestedTTLSeconds = 86400
				c.Renewal.DefaultTTLSeconds = 3600
				c.Renewal.RenewBeforeSeconds = 3600
			},
			wantErr: "renew_before_seconds",
		},
		{
			name:    "hydrate max_pages_per_ping exceeds hard cap",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Hydrate.MaxPagesPerPing = 21 },
			wantErr: "max_pages_per_ping",
		},
		{
			name:    "hydrate pagination path without binding",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Hydrate.PageTokenBinding = "" },
			wantErr: "must be set together",
		},
		{
			name:    "hydrate cursor path without state key",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Hydrate.CursorStateKey = "" },
			wantErr: "must be set together",
		},
		{
			name:    "hydrate invalid cursor state key",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Hydrate.CursorStateKey = "123-bad" },
			wantErr: "cursor_state_key",
		},
		{
			name:    "hydrate unsupported delivery mode",
			fixture: "v1_googledrive.json",
			mutate:  func(c *Config) { c.Hydrate.DeliveryMode = "stream" },
			wantErr: "delivery_mode",
		},
		{
			name:    "input name fails regex",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "9invalid", Type: InputFieldTypeString})
			},
			wantErr: "inputs[2].name is invalid",
		},
		{
			name:    "input name secret rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "webhook_secret", Type: InputFieldTypeString})
			},
			wantErr: "secret-bearing",
		},
		{
			name:    "input name token rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "accessToken", Type: InputFieldTypeString})
			},
			wantErr: "secret-bearing",
		},
		{
			name:    "input name password rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "userPassword", Type: InputFieldTypeString})
			},
			wantErr: "secret-bearing",
		},
		{
			name:    "input name api_key rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "provider_api_key", Type: InputFieldTypeString})
			},
			wantErr: "secret-bearing",
		},
		{
			name:    "input name authorization rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "authorizationHeader", Type: InputFieldTypeString})
			},
			wantErr: "secret-bearing",
		},
		{
			name:    "input duplicate name rejected",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Inputs = append(c.Inputs, InputField{Name: "supportsAllDrives", Type: InputFieldTypeBoolean})
			},
			wantErr: "duplicated",
		},
		{
			name:    "state_paths invalid key",
			fixture: "v1_googledrive.json",
			mutate: func(c *Config) {
				c.Prepare[0].Extract.StatePaths["bad key"] = "startPageToken"
			},
			wantErr: "state_paths",
		},
		{
			name:    "expires_at_format without path",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Extract.ExpiresAtFormat = ExpiryRFC3339
			},
			wantErr: "requires expires_at_path",
		},
		{
			name:    "expires_at_path without format",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Extract.ExpiresAtPath = "expires_at"
			},
			wantErr: "expires_at_format",
		},
		{
			name:    "binding unsupported location",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Bindings[0].Location = "cookie"
			},
			wantErr: "location",
		},
		{
			name:    "binding nil value",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Bindings[0].Value = nil
			},
			wantErr: "value is required",
		},
		{
			name:    "binding map literal rejected",
			fixture: "v1_stripe.json",
			mutate: func(c *Config) {
				c.Register.Bindings[0].Value = map[string]any{"nested": true}
			},
			wantErr: "unsupported literal type",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := loadFixtureConfig(t, tc.fixture)
			tc.mutate(&cfg)
			err := NormalizeAndValidate(&cfg)
			// Every negative test case must fail with the expected validation reason.
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

// TestConnectionScopeAllowsResourceExpressions confirms ${resource.*} bindings
// are permitted on connection-scoped lifecycles.
func TestConnectionScopeAllowsResourceExpressions(t *testing.T) {
	cfg := loadFixtureConfig(t, "v1_msgraph.json")
	cfg.Register.Bindings = append(cfg.Register.Bindings, ParameterBinding{
		Location: BindingLocationBody,
		Name:     "tenantId",
		Value:    "${resource.metadata.tenant_id}",
	})
	if err := NormalizeAndValidate(&cfg); err != nil {
		t.Fatalf("expected connection scope to allow ${resource.*}: %v", err)
	}
}

// TestValidateWithContractChecksEveryStepOperationID verifies contract validation
// rejects missing operations only when Contract.Complete is true.
func TestValidateWithContractChecksEveryStepOperationID(t *testing.T) {
	driveCfg := loadFixtureConfig(t, "v1_googledrive.json")
	// Incomplete contracts skip operation existence checks so draft editors remain usable.
	if err := NormalizeAndValidateWithContract(&driveCfg, Contract{Complete: false}); err != nil {
		t.Fatalf("incomplete contract should pass: %v", err)
	}

	// Removing each required Drive operation one at a time must fail against a complete contract.
	allDriveOps := []string{
		"drive.changes.getStartPageToken",
		"drive.changes.watch",
		"drive.channels.stop",
		"drive.changes.list",
	}
	for omitIdx, omitted := range allDriveOps {
		subset := make([]string, 0, len(allDriveOps)-1)
		for i, op := range allDriveOps {
			if i != omitIdx {
				subset = append(subset, op)
			}
		}
		err := NormalizeAndValidateWithContract(&driveCfg, NewContract(subset))
		// Every step operation must be checked against the complete contract.
		if err == nil || !strings.Contains(err.Error(), omitted) {
			t.Fatalf("omitting %q: err = %v, want missing operation error", omitted, err)
		}
	}

	// Verify patch renew_step operation_id is also enforced against complete contracts.
	graphCfg := loadFixtureConfig(t, "v1_msgraph.json")
	err := NormalizeAndValidateWithContract(&graphCfg, NewContract([]string{"subscriptions.create", "subscriptions.delete"}))
	if err == nil || !strings.Contains(err.Error(), "renewal.renew_step.operation_id") {
		t.Fatalf("omitting renew_step op: err = %v, want renewal.renew_step.operation_id error", err)
	}
}

// readFixtureBytes loads one frozen webhook lifecycle fixture from contract-fixtures.
func readFixtureBytes(t *testing.T, name string) []byte {
	t.Helper()
	path := filepath.Join("..", "..", "..", "..", "contract-fixtures", "webhooklifecycle", name)
	payload, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read fixture %s: %v", path, err)
	}
	return payload
}

// loadFixtureConfig strictly decodes a frozen fixture into Config for mutation tests.
func loadFixtureConfig(t *testing.T, name string) Config {
	t.Helper()
	var cfg Config
	if err := json.Unmarshal(readFixtureBytes(t, name), &cfg); err != nil {
		t.Fatalf("decode fixture %s: %v", name, err)
	}
	return cfg
}

// assertSemanticJSONEqual compares two JSON payloads independent of key ordering or formatting.
func assertSemanticJSONEqual(t *testing.T, gotPayload, wantPayload []byte) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(gotPayload, &got); err != nil {
		t.Fatalf("decode got JSON: %v", err)
	}
	if err := json.Unmarshal(wantPayload, &want); err != nil {
		t.Fatalf("decode want JSON: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("JSON mismatch\ngot:  %s\nwant: %s", gotPayload, wantPayload)
	}
}

// assertYAMLRoundTrip ensures YAML marshaling and unmarshaling preserves every lifecycle field.
func assertYAMLRoundTrip(t *testing.T, cfg Config) {
	t.Helper()
	yamlBytes, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal YAML: %v", err)
	}
	var decoded Config
	if err := yaml.Unmarshal(yamlBytes, &decoded); err != nil {
		t.Fatalf("unmarshal YAML: %v", err)
	}
	// Compare JSON projections because YAML decodes numeric literals as int while JSON uses float64.
	gotJSON, err := json.Marshal(decoded)
	if err != nil {
		t.Fatalf("marshal YAML-decoded config: %v", err)
	}
	wantJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal original config: %v", err)
	}
	assertSemanticJSONEqual(t, gotJSON, wantJSON)
}
