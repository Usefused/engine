// Package webhooklifecycle owns the provider-neutral, credential-free webhook
// lifecycle hook contract shared by Registry, Engine, and CLI.
package webhooklifecycle

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/Usefused/engine/internal/shared/signaturepolicy"
)

// Version is the closed wire schema revision for webhook lifecycle contracts.
const Version = 1

const (
	// MinTTLSeconds bounds the shortest allowable requested or default channel TTL.
	MinTTLSeconds int64 = 300
	// MaxTTLSeconds bounds the longest allowable requested or default channel TTL (30 days).
	MaxTTLSeconds int64 = 2592000
	// MinGraceWindowSeconds guarantees overlap during recreate channel rotation.
	MinGraceWindowSeconds int64 = 30
	// MaxGraceWindowSeconds prevents indefinitely lingering draining channels.
	MaxGraceWindowSeconds int64 = 3600
	// DefaultGraceWindowSeconds is applied when recreate renewal omits grace_window_seconds.
	DefaultGraceWindowSeconds int64 = 300

	// DefaultMaxPagesPerPing limits hydration work per inbound ping unless explicitly tuned.
	DefaultMaxPagesPerPing = 5
	// MaxPagesPerPingCap enforces an upper bound on per-ping provider pagination loops.
	MaxPagesPerPingCap = 20

	// MaxPrepareSteps bounds pre-registration API calls per subscription lifecycle.
	MaxPrepareSteps = 2
	// MaxInputs caps non-secret input declarations on a single lifecycle contract.
	MaxInputs = 32
	// MaxBindingsPerStep prevents unbounded parameter binding lists in one hook step.
	MaxBindingsPerStep = 64
	// MaxStatePaths caps opaque non-secret cursor/state keys extracted per step.
	MaxStatePaths = 32
	// MaxIgnoreEvents caps handshake/ping event names skipped before delivery or hydration.
	MaxIgnoreEvents = 32
	// MaxEnumValues caps allowed option counts on one lifecycle input field.
	MaxEnumValues = 64
	// MaxTextLength caps path and free-text metadata strings across lifecycle contracts.
	MaxTextLength = 512
)

// Scope defines whether remote subscriptions are managed once per workspace
// webhook registration or once per connected OAuth/OIDC user connection.
type Scope string

const (
	// ScopeWorkspace creates one remote registration per workspace webhook using bucket credentials.
	ScopeWorkspace Scope = "workspace"
	// ScopeConnection creates one remote subscription per (webhook, auth_connection) pair.
	ScopeConnection Scope = "connection"
)

// VerifyMode selects how Engine authenticates inbound webhook deliveries for managed subscriptions.
type VerifyMode string

const (
	// VerifyInherited delegates verification to IncomingWebhookConfig.SignaturePolicy or AuthType,
	// optionally binding ${webhook.signing_secret} to a register-returned signing secret.
	VerifyInherited VerifyMode = "inherited"
	// VerifyChannelToken authenticates requests using per-subscription generated channel_id and channel_token values.
	VerifyChannelToken VerifyMode = "channel_token"
)

// RenewalStrategy defines how expiring remote subscriptions are extended before expiry.
type RenewalStrategy string

const (
	// RenewalPatch extends an existing remote subscription in place via RenewalConfig.RenewStep.
	RenewalPatch RenewalStrategy = "patch"
	// RenewalRecreate registers a replacement channel before draining and stopping the superseded channel.
	RenewalRecreate RenewalStrategy = "recreate"
)

// ExpiryFormat defines how ResponseExtract.ExpiresAtPath is parsed into a UTC timestamp.
type ExpiryFormat string

const (
	// ExpiryRFC3339 parses an RFC 3339 timestamp string.
	ExpiryRFC3339 ExpiryFormat = "rfc3339"
	// ExpiryUnixSeconds parses a Unix epoch timestamp in seconds (numeric or decimal string).
	ExpiryUnixSeconds ExpiryFormat = "unix_seconds"
	// ExpiryUnixMillis parses a Unix epoch timestamp in milliseconds (numeric or decimal string).
	ExpiryUnixMillis ExpiryFormat = "unix_millis"
	// ExpiryTTLSeconds parses a relative lifetime in seconds from the registration response time.
	ExpiryTTLSeconds ExpiryFormat = "ttl_seconds"
)

// HydrateDeliveryMode selects whether hydrated delta items are published individually or as one batch.
type HydrateDeliveryMode string

const (
	// HydrateFanOut emits one event message per item extracted from ItemsPath.
	HydrateFanOut HydrateDeliveryMode = "fan_out"
	// HydrateBatch emits one combined event message carrying the extracted items slice.
	HydrateBatch HydrateDeliveryMode = "batch"
)

// InputFieldType identifies the bounded value type for one non-secret lifecycle input.
type InputFieldType string

const (
	// InputFieldTypeString accepts a non-secret string parameter.
	InputFieldTypeString InputFieldType = "string"
	// InputFieldTypeBoolean accepts a boolean parameter.
	InputFieldTypeBoolean InputFieldType = "boolean"
	// InputFieldTypeInteger accepts an integer parameter.
	InputFieldTypeInteger InputFieldType = "integer"
	// InputFieldTypeStringArray accepts a slice of non-secret strings.
	InputFieldTypeStringArray InputFieldType = "string_array"
)

const (
	// BindingLocationPath binds a parameter into the operation URL path template.
	BindingLocationPath = "path"
	// BindingLocationQuery binds a parameter into the operation query string.
	BindingLocationQuery = "query"
	// BindingLocationHeader binds a parameter into an outbound HTTP request header.
	BindingLocationHeader = "header"
	// BindingLocationBody binds a parameter into the JSON request body using a dot or JSON-pointer path.
	BindingLocationBody = "body"
)

// Config is the versioned, credential-free provider webhook lifecycle contract
// persisted under IncomingWebhookConfig.Lifecycle.
type Config struct {
	Version    int             `json:"version" yaml:"version"`
	Scope      Scope           `json:"scope" yaml:"scope"`
	Inputs     []InputField    `json:"inputs,omitempty" yaml:"inputs,omitempty"`
	Verify     *VerifyConfig   `json:"verify,omitempty" yaml:"verify,omitempty"`
	Prepare    []OperationStep `json:"prepare,omitempty" yaml:"prepare,omitempty"`
	Register   OperationStep   `json:"register" yaml:"register"`
	Renewal    *RenewalConfig  `json:"renewal,omitempty" yaml:"renewal,omitempty"`
	Unregister *OperationStep  `json:"unregister,omitempty" yaml:"unregister,omitempty"`
	Hydrate    *HydrateConfig  `json:"hydrate,omitempty" yaml:"hydrate,omitempty"`
}

// UnmarshalJSON rejects unknown fields and trailing JSON values so every
// ingress observes one closed webhook lifecycle contract.
func (c *Config) UnmarshalJSON(data []byte) error {
	type configAlias Config
	var decoded configAlias
	// Strict decoding prevents typos or unsupported fields from silently passing admission.
	if err := decodeStrictJSON(data, &decoded); err != nil {
		return err
	}
	*c = Config(decoded)
	return nil
}

// decodeStrictJSON decodes exactly one JSON object with unknown fields disallowed.
func decodeStrictJSON(data []byte, target any) error {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	// Decode exactly one lifecycle document so concatenated payloads cannot hide unaudited fields.
	if err := decoder.Decode(target); err != nil {
		return err
	}
	return requireJSONEOF(decoder)
}

// requireJSONEOF distinguishes harmless trailing whitespace from a second unaudited JSON value.
func requireJSONEOF(decoder *json.Decoder) error {
	var trailing any
	err := decoder.Decode(&trailing)
	// EOF is the only valid completion because the lifecycle contract contains exactly one value.
	if errors.Is(err, io.EOF) {
		return nil
	}
	// Surface malformed trailing syntax without echoing caller input that could contain sensitive data.
	if err != nil {
		return fmt.Errorf("invalid trailing webhook lifecycle data: %w", err)
	}
	return errors.New("invalid trailing webhook lifecycle data")
}

// InputField declares one non-secret parameter that workspace webhook configs
// may supply under managed.params for binding into lifecycle steps.
type InputField struct {
	Name        string         `json:"name" yaml:"name"`
	Type        InputFieldType `json:"type,omitempty" yaml:"type,omitempty"`
	Description string         `json:"description,omitempty" yaml:"description,omitempty"`
	Required    bool           `json:"required,omitempty" yaml:"required,omitempty"`
	Default     any            `json:"default,omitempty" yaml:"default,omitempty"`
	Enum        []string       `json:"enum,omitempty" yaml:"enum,omitempty"`
}

// OperationStep binds one pinned service-version operation and optional response extraction rules.
type OperationStep struct {
	OperationID string             `json:"operation_id" yaml:"operation_id"`
	Bindings    []ParameterBinding `json:"bindings,omitempty" yaml:"bindings,omitempty"`
	Extract     *ResponseExtract   `json:"extract,omitempty" yaml:"extract,omitempty"`
}

// ParameterBinding maps a typed literal or closed ${webhook.*} / ${resource.*} reference
// onto one request location of a pinned OpenAPI operation.
type ParameterBinding struct {
	Location string `json:"location" yaml:"location"`
	Name     string `json:"name" yaml:"name"`
	Value    any    `json:"value" yaml:"value"`
	Optional bool   `json:"optional,omitempty" yaml:"optional,omitempty"`
}

// ResponseExtract captures remote subscription identifiers, expiry metadata,
// optional provider-returned signing secrets, and opaque non-secret state cursors.
type ResponseExtract struct {
	RemoteIDPath      string            `json:"remote_id_path,omitempty" yaml:"remote_id_path,omitempty"`
	ResourceIDPath    string            `json:"resource_id_path,omitempty" yaml:"resource_id_path,omitempty"`
	ExpiresAtPath     string            `json:"expires_at_path,omitempty" yaml:"expires_at_path,omitempty"`
	ExpiresAtFormat   ExpiryFormat      `json:"expires_at_format,omitempty" yaml:"expires_at_format,omitempty"`
	SigningSecretPath string            `json:"signing_secret_path,omitempty" yaml:"signing_secret_path,omitempty"`
	StatePaths        map[string]string `json:"state_paths,omitempty" yaml:"state_paths,omitempty"`
}

// VerifyConfig declares per-subscription ingress authentication and handshake event filtering.
type VerifyConfig struct {
	Mode         VerifyMode                   `json:"mode" yaml:"mode"`
	ChannelID    *signaturepolicy.ValueSource `json:"channel_id,omitempty" yaml:"channel_id,omitempty"`
	ChannelToken *signaturepolicy.ValueSource `json:"channel_token,omitempty" yaml:"channel_token,omitempty"`
	ResourceID   *signaturepolicy.ValueSource `json:"resource_id,omitempty" yaml:"resource_id,omitempty"`
	IgnoreEvents []string                     `json:"ignore_events,omitempty" yaml:"ignore_events,omitempty"`
}

// RenewalConfig defines how Engine keeps expiring remote subscriptions alive before expiry.
type RenewalConfig struct {
	Strategy            RenewalStrategy `json:"strategy" yaml:"strategy"`
	RequestedTTLSeconds int64           `json:"requested_ttl_seconds" yaml:"requested_ttl_seconds"`
	DefaultTTLSeconds   int64           `json:"default_ttl_seconds,omitempty" yaml:"default_ttl_seconds,omitempty"`
	RenewBeforeSeconds  int64           `json:"renew_before_seconds" yaml:"renew_before_seconds"`
	GraceWindowSeconds  int64           `json:"grace_window_seconds,omitempty" yaml:"grace_window_seconds,omitempty"`
	RenewStep           *OperationStep  `json:"renew_step,omitempty" yaml:"renew_step,omitempty"`
}

// HydrateConfig declares bounded post-ping delta fetching for thin-ping providers.
type HydrateConfig struct {
	Step              OperationStep       `json:"step" yaml:"step"`
	ItemsPath         string              `json:"items_path" yaml:"items_path"`
	NextPageTokenPath string              `json:"next_page_token_path,omitempty" yaml:"next_page_token_path,omitempty"`
	PageTokenBinding  string              `json:"page_token_binding,omitempty" yaml:"page_token_binding,omitempty"`
	NewCursorPath     string              `json:"new_cursor_path,omitempty" yaml:"new_cursor_path,omitempty"`
	CursorStateKey    string              `json:"cursor_state_key,omitempty" yaml:"cursor_state_key,omitempty"`
	MaxPagesPerPing   int                 `json:"max_pages_per_ping,omitempty" yaml:"max_pages_per_ping,omitempty"`
	DeliveryMode      HydrateDeliveryMode `json:"delivery_mode" yaml:"delivery_mode"`
	EventNamePath     string              `json:"event_name_path,omitempty" yaml:"event_name_path,omitempty"`
	FallbackEventName string              `json:"fallback_event_name,omitempty" yaml:"fallback_event_name,omitempty"`
}

// Operation identifies one pinned service operation available to lifecycle hook steps.
type Operation struct {
	ID     string `json:"id" yaml:"id"`
	Method string `json:"method,omitempty" yaml:"method,omitempty"`
}

// Contract supplies the pinned service-version operations for authoritative validation
// without coupling this package to Registry or Engine database models.
type Contract struct {
	Operations []Operation `json:"operations,omitempty" yaml:"operations,omitempty"`
	Complete   bool        `json:"complete,omitempty" yaml:"complete,omitempty"`
}

// NewContract builds a complete validation contract from pinned operation IDs.
func NewContract(operationIDs []string) Contract {
	operations := make([]Operation, 0, len(operationIDs))
	// Preserve caller-provided IDs as pinned contract entries for authoritative validation.
	for _, id := range operationIDs {
		operations = append(operations, Operation{ID: id})
	}
	return Contract{Operations: operations, Complete: true}
}
