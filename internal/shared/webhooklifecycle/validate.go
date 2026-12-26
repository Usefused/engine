package webhooklifecycle

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strings"

	"github.com/Usefused/engine/internal/shared/signaturepolicy"
)

var (
	// headerNamePattern matches RFC 9110 HTTP token header names.
	headerNamePattern = regexp.MustCompile(`^[!#$%&'*+\-.^_` + "`" + `|~0-9A-Za-z]+$`)
	// sourceIdentifierPattern matches query parameter and header field key names.
	sourceIdentifierPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)
	// jsonPathPattern matches the bounded JSON body path grammar shared with signaturepolicy.
	jsonPathPattern = regexp.MustCompile(`^\$(?:\.[A-Za-z0-9_-]+)+$`)
	// secretInputSubstrings blocks credential-looking parameter names from non-secret Inputs.
	secretInputSubstrings = []string{
		"secret",
		"token",
		"password",
		"passwd",
		"api_key",
		"apikey",
		"authorization",
		"credential",
		"private_key",
		"privatekey",
	}
)

// Validate enforces all closed schema, security, and bound invariants on a lifecycle contract.
func Validate(config *Config) error {
	// An omitted lifecycle contract preserves existing manual webhook registration behavior.
	if config == nil {
		return nil
	}
	// Unknown versions fail closed so older runtimes never drop new lifecycle semantics.
	if config.Version != Version {
		return fmt.Errorf("webhook lifecycle version must be %d", Version)
	}
	// Scope controls credential sourcing and resource binding eligibility and must be explicit.
	if config.Scope != ScopeWorkspace && config.Scope != ScopeConnection {
		return fmt.Errorf("webhook lifecycle scope %q is unsupported", config.Scope)
	}
	// Inputs declare non-secret parameters and must be validated before step bindings.
	if err := validateInputs(config.Inputs); err != nil {
		return err
	}
	// Prepare steps are capped to keep registration latency and blast radius bounded.
	if err := validatePrepareSteps(config.Prepare, config.Scope); err != nil {
		return err
	}
	// Register is mandatory because every managed subscription must create a remote registration.
	if err := validateStep(&config.Register, config.Scope, "register"); err != nil {
		return err
	}
	// Verify checks channel_token sources and confirms register binds channel_id and channel_token.
	if err := validateVerify(config.Verify, &config.Register); err != nil {
		return err
	}
	// Renewal checks strategy-specific renew_step, TTL, renew_before, and grace window bounds.
	if err := validateRenewal(config.Renewal, config.Scope); err != nil {
		return err
	}
	// Unregister is optional; when present it must reference a valid pinned step.
	if config.Unregister != nil {
		// Validate unregister bindings with the same scope restrictions as register.
		if err := validateStep(config.Unregister, config.Scope, "unregister"); err != nil {
			return err
		}
	}
	// Hydrate is optional; when present it enforces bounded paging and delivery semantics.
	return validateHydrate(config.Hydrate, config.Scope)
}

// ValidateWithContract runs Validate and, when contract.Complete is true, verifies that
// every referenced operation_id exists in the pinned service version's contract.
func ValidateWithContract(config *Config, contract Contract) error {
	// Structural validation always runs first so malformed configs fail deterministically.
	if err := Validate(config); err != nil {
		return err
	}
	// Skip operation lookup when no lifecycle is configured or the caller passed an incomplete contract.
	if config == nil || !contract.Complete {
		return nil
	}
	allowed := contractOperationSet(contract.Operations)
	return validateContractOperations(config, allowed)
}

// contractOperationSet builds a lookup set of pinned operation IDs for contract verification.
func contractOperationSet(operations []Operation) map[string]struct{} {
	allowed := make(map[string]struct{}, len(operations))
	// Ignore blank entries so malformed contract rows cannot match an operation ID.
	for _, operation := range operations {
		if trimmed := strings.TrimSpace(operation.ID); trimmed != "" {
			allowed[trimmed] = struct{}{}
		}
	}
	return allowed
}

// validateContractOperations verifies every lifecycle step operation_id against pinned service operations.
func validateContractOperations(config *Config, allowed map[string]struct{}) error {
	// Every prepare step must execute a pinned operation rather than an arbitrary URL.
	for index := range config.Prepare {
		if err := requireContractOperation(allowed, config.Prepare[index].OperationID, fmt.Sprintf("prepare[%d]", index)); err != nil {
			return err
		}
	}
	// Register must reference a pinned operation in the service contract.
	if err := requireContractOperation(allowed, config.Register.OperationID, "register"); err != nil {
		return err
	}
	// Patch renewal's renew_step must reference a pinned operation when configured.
	if config.Renewal != nil && config.Renewal.RenewStep != nil {
		if err := requireContractOperation(allowed, config.Renewal.RenewStep.OperationID, "renewal.renew_step"); err != nil {
			return err
		}
	}
	// Unregister must reference a pinned operation when configured.
	if config.Unregister != nil {
		if err := requireContractOperation(allowed, config.Unregister.OperationID, "unregister"); err != nil {
			return err
		}
	}
	// Hydrate must reference a pinned operation when configured.
	if config.Hydrate != nil {
		if err := requireContractOperation(allowed, config.Hydrate.Step.OperationID, "hydrate.step"); err != nil {
			return err
		}
	}
	return nil
}

// requireContractOperation fails closed when a lifecycle step references an unpinned operation_id.
func requireContractOperation(allowed map[string]struct{}, operationID, field string) error {
	// Every lifecycle hook must map to an audited OpenAPI operation in this exact service version.
	if _, ok := allowed[operationID]; !ok {
		return fmt.Errorf("%s.operation_id %q does not exist in pinned service contract", field, operationID)
	}
	return nil
}

// validateInputs enforces identifier syntax, non-secret naming, uniqueness, and literal defaults.
func validateInputs(inputs []InputField) error {
	// Cap total inputs to keep managed webhook configuration surfaces bounded.
	if len(inputs) > MaxInputs {
		return fmt.Errorf("inputs may contain at most %d entries", MaxInputs)
	}
	seen := make(map[string]struct{}, len(inputs))
	for index := range inputs {
		// Validate each field independently to pinpoint exact errors for config authors.
		if err := validateInputField(inputs[index], index); err != nil {
			return err
		}
		// Reject duplicate parameter names so runtime binding lookup stays unambiguous.
		if _, exists := seen[inputs[index].Name]; exists {
			return fmt.Errorf("inputs[%d].name %q is duplicated", index, inputs[index].Name)
		}
		seen[inputs[index].Name] = struct{}{}
	}
	return nil
}

// validateInputField checks one declared non-secret lifecycle input field.
func validateInputField(field InputField, index int) error {
	// Input names must satisfy the bounded identifier grammar used by ${webhook.params.<key>}.
	if !lifecycleKeyPattern.MatchString(field.Name) {
		return fmt.Errorf("inputs[%d].name is invalid", index)
	}
	// Reject secret-looking names because Credentials/secrets belong exclusively in buckets or OAuth connections.
	if isSecretLookingInputName(field.Name) {
		return fmt.Errorf("inputs[%d].name %q appears secret-bearing; inputs only allow non-secret params", index, field.Name)
	}
	// Reject unsupported input types rather than silently ignoring caller schema declarations.
	if field.Type != "" && !validInputFieldType(field.Type) {
		return fmt.Errorf("inputs[%d].type %q is unsupported", index, field.Type)
	}
	// Reject control characters or unbounded description prose.
	if !validOptionalText(field.Description) {
		return fmt.Errorf("inputs[%d].description is invalid", index)
	}
	// Validate optional enum choices when present.
	if err := validateInputEnum(field.Enum, index); err != nil {
		return err
	}
	// Validate default literal compatibility when a default value is supplied.
	if field.Default != nil {
		if err := validateInputDefault(field.Default, field.Type, index); err != nil {
			return err
		}
	}
	return nil
}

// isSecretLookingInputName blocks common secret/credential naming patterns from non-secret inputs.
func isSecretLookingInputName(name string) bool {
	lower := strings.ToLower(name)
	// Substring matching catches variants like client_secret, authToken, webhookPassword, or x_api_key.
	for _, forbidden := range secretInputSubstrings {
		if strings.Contains(lower, forbidden) {
			return true
		}
	}
	return false
}

// validInputFieldType reports whether value is a supported closed input type.
func validInputFieldType(value InputFieldType) bool {
	// Explicit type set keeps CLI and UI form generation deterministic.
	switch value {
	case InputFieldTypeString, InputFieldTypeBoolean, InputFieldTypeInteger, InputFieldTypeStringArray:
		return true
	default:
		return false
	}
}

// validateInputEnum bounds and validates optional enum option lists.
func validateInputEnum(values []string, index int) error {
	// Cap enum size to avoid oversized serialized policies.
	if len(values) > MaxEnumValues {
		return fmt.Errorf("inputs[%d].enum may contain at most %d entries", index, MaxEnumValues)
	}
	seen := make(map[string]struct{}, len(values))
	for _, entry := range values {
		// Each option must be bounded printable text.
		if !validRequiredText(entry) {
			return fmt.Errorf("inputs[%d].enum contains an invalid value", index)
		}
		// Reject duplicate options so policy hashes stay canonical.
		if _, exists := seen[entry]; exists {
			return fmt.Errorf("inputs[%d].enum contains duplicate value %q", index, entry)
		}
		seen[entry] = struct{}{}
	}
	return nil
}

// validateInputDefault verifies that an input default is a safe literal matching the declared type.
func validateInputDefault(value any, fieldType InputFieldType, index int) error {
	// Enforce declared type when specified, or accept any safe scalar/string-slice literal otherwise.
	switch fieldType {
	case InputFieldTypeString:
		return validateStringLiteral(value, fmt.Sprintf("inputs[%d].default", index))
	case InputFieldTypeBoolean:
		if _, ok := value.(bool); !ok {
			return fmt.Errorf("inputs[%d].default must be a boolean", index)
		}
		return nil
	case InputFieldTypeInteger:
		if !isIntegerLiteral(value) {
			return fmt.Errorf("inputs[%d].default must be an integer", index)
		}
		return nil
	case InputFieldTypeStringArray:
		return validateStringSliceLiteral(value, fmt.Sprintf("inputs[%d].default", index))
	default:
		return validateLiteralValue(value, fmt.Sprintf("inputs[%d].default", index))
	}
}

// validatePrepareSteps caps and validates pre-registration preparation steps.
func validatePrepareSteps(steps []OperationStep, scope Scope) error {
	// Bounding prepare steps prevents multi-hop API chains during registration.
	if len(steps) > MaxPrepareSteps {
		return fmt.Errorf("prepare may contain at most %d steps", MaxPrepareSteps)
	}
	for index := range steps {
		if err := validateStep(&steps[index], scope, fmt.Sprintf("prepare[%d]", index)); err != nil {
			return err
		}
	}
	return nil
}

// validateStep verifies one hook step's operation_id, parameter bindings, and response extraction.
func validateStep(step *OperationStep, scope Scope, field string) error {
	// Nil check protects direct callers against missing required steps.
	if step == nil {
		return fmt.Errorf("%s is required", field)
	}
	// Every step must target an explicit pinned operation_id.
	if !validRequiredText(step.OperationID) {
		return fmt.Errorf("%s.operation_id is required", field)
	}
	// Bound total parameter bindings per step.
	if len(step.Bindings) > MaxBindingsPerStep {
		return fmt.Errorf("%s.bindings may contain at most %d entries", field, MaxBindingsPerStep)
	}
	for index := range step.Bindings {
		if err := validateBinding(step.Bindings[index], scope, fmt.Sprintf("%s.bindings[%d]", field, index)); err != nil {
			return err
		}
	}
	return validateExtract(step.Extract, field+".extract")
}

// validateBinding checks one parameter binding's location, name, literal/expression value, and scope rules.
func validateBinding(binding ParameterBinding, scope Scope, field string) error {
	// Validate target location and parameter name shape.
	if err := validateBindingTarget(binding.Location, binding.Name, field); err != nil {
		return err
	}
	// Every binding must supply an explicit literal or closed reference value.
	if binding.Value == nil {
		return fmt.Errorf("%s.value is required", field)
	}
	// String values are parsed through the closed expression grammar.
	if raw, ok := binding.Value.(string); ok {
		return validateBindingString(raw, scope, field)
	}
	return validateLiteralValue(binding.Value, field+".value")
}

// validateBindingTarget enforces closed request locations and valid parameter naming per location.
func validateBindingTarget(location, name, field string) error {
	// Location restricts bindings to audited OpenAPI request slots.
	switch location {
	case BindingLocationHeader:
		// Outbound headers must be valid RFC 9110 header tokens.
		if !headerNamePattern.MatchString(name) {
			return fmt.Errorf("%s.name is not a valid header name", field)
		}
		return nil
	case BindingLocationPath, BindingLocationQuery:
		// Path and query parameter names must be non-empty bounded text without control characters.
		if !validRequiredText(name) {
			return fmt.Errorf("%s.name is required", field)
		}
		return nil
	case BindingLocationBody:
		// Body paths use non-empty bounded dot or JSON-pointer notation.
		if !validRequiredText(name) {
			return fmt.Errorf("%s.name is required", field)
		}
		return nil
	default:
		return fmt.Errorf("%s.location %q is unsupported", field, location)
	}
}

// validateBindingString parses one string binding and enforces scope restrictions on ${resource.*}.
func validateBindingString(raw string, scope Scope, field string) error {
	// Reject control characters and oversized literal strings.
	if len(raw) > MaxTextLength || strings.ContainsAny(raw, "\r\n\x00") {
		return fmt.Errorf("%s.value is invalid", field)
	}
	expr, err := ParseExpression(raw)
	// Reject arbitrary template strings or unrecognized references rather than downgrading to literals.
	if err != nil {
		return fmt.Errorf("%s.value: %w", field, err)
	}
	// Connection resource references have no auth_connection on workspace-scoped webhooks.
	if expr.Kind == SourceConnectionResource && scope == ScopeWorkspace {
		return fmt.Errorf("%s.value cannot reference ${resource.*} when scope is %q", field, ScopeWorkspace)
	}
	return nil
}

// validateExtract checks optional response extraction paths, expiry formatting, and state keys.
func validateExtract(extract *ResponseExtract, field string) error {
	// Steps that ignore response payloads omit extract.
	if extract == nil {
		return nil
	}
	// Optional single-field paths must be bounded printable strings when supplied.
	for pathName, pathValue := range map[string]string{
		"remote_id_path":      extract.RemoteIDPath,
		"resource_id_path":    extract.ResourceIDPath,
		"expires_at_path":     extract.ExpiresAtPath,
		"signing_secret_path": extract.SigningSecretPath,
	} {
		if !validOptionalText(pathValue) {
			return fmt.Errorf("%s.%s is invalid", field, pathName)
		}
	}
	// Expiry format and path must agree so runtime never guesses how to parse expiry timestamps.
	if err := validateExpiryExtract(extract.ExpiresAtPath, extract.ExpiresAtFormat, field); err != nil {
		return err
	}
	return validateStatePaths(extract.StatePaths, field+".state_paths")
}

// validateExpiryExtract ensures expires_at_path and expires_at_format are paired and supported.
func validateExpiryExtract(path string, format ExpiryFormat, field string) error {
	// Omitting both fields is valid for non-expiring subscriptions or fixed-TTL renewals.
	if path == "" && format == "" {
		return nil
	}
	// Specifying a format without an extraction path indicates a broken contract.
	if path == "" {
		return fmt.Errorf("%s.expires_at_format requires expires_at_path", field)
	}
	// Only the closed set of timestamp/TTL formats is supported at runtime.
	if !validExpiryFormat(format) {
		return fmt.Errorf("%s.expires_at_format %q is unsupported", field, format)
	}
	return nil
}

// validExpiryFormat reports whether format is one of the closed expiry parsing modes.
func validExpiryFormat(format ExpiryFormat) bool {
	switch format {
	case ExpiryRFC3339, ExpiryUnixSeconds, ExpiryUnixMillis, ExpiryTTLSeconds:
		return true
	default:
		return false
	}
}

// validateStatePaths validates opaque non-secret cursor/state extraction mappings.
func validateStatePaths(paths map[string]string, field string) error {
	// Cap total extracted state keys per step.
	if len(paths) > MaxStatePaths {
		return fmt.Errorf("%s may contain at most %d entries", field, MaxStatePaths)
	}
	for key, path := range paths {
		// State keys must satisfy the same bounded identifier regex as ${webhook.state.<key>}.
		if !lifecycleKeyPattern.MatchString(key) {
			return fmt.Errorf("%s key %q is invalid", field, key)
		}
		// Every state key must point to a non-empty bounded response path.
		if !validRequiredText(path) {
			return fmt.Errorf("%s[%q] path is invalid", field, key)
		}
	}
	return nil
}

// validateVerify checks verification mode, channel_token sources, register bindings, and ignored events.
func validateVerify(verify *VerifyConfig, register *OperationStep) error {
	// Omitted verify config inherits standard incoming webhook verification.
	if verify == nil {
		return nil
	}
	// Validate optional ignored handshake event names regardless of mode.
	if err := validateIgnoreEvents(verify.IgnoreEvents); err != nil {
		return err
	}
	// Mode selects between inherited signature verification and per-subscription channel tokens.
	switch verify.Mode {
	case VerifyInherited:
		return validateInheritedVerify(verify)
	case VerifyChannelToken:
		return validateChannelTokenVerify(verify, register)
	default:
		return fmt.Errorf("verify.mode %q is unsupported", verify.Mode)
	}
}

// validateInheritedVerify rejects channel-token-only selectors on inherited verification mode.
func validateInheritedVerify(verify *VerifyConfig) error {
	// Reject unused channel selectors so callers cannot mistakenly expect channel_token verification.
	if verify.ChannelID != nil || verify.ChannelToken != nil || verify.ResourceID != nil {
		return errors.New("verify.mode \"inherited\" cannot set channel_id, channel_token, or resource_id")
	}
	return nil
}

// validateChannelTokenVerify requires channel sources and corresponding register bindings.
func validateChannelTokenVerify(verify *VerifyConfig, register *OperationStep) error {
	// Both channel_id and channel_token sources are mandatory to look up and authenticate pings.
	if verify.ChannelID == nil || verify.ChannelToken == nil {
		return errors.New("verify.mode \"channel_token\" requires both channel_id and channel_token sources")
	}
	// Validate channel_id selector shape.
	if err := validateValueSource(*verify.ChannelID); err != nil {
		return fmt.Errorf("verify.channel_id: %w", err)
	}
	// Validate channel_token selector shape.
	if err := validateValueSource(*verify.ChannelToken); err != nil {
		return fmt.Errorf("verify.channel_token: %w", err)
	}
	// Optional resource_id selector adds an extra defense-in-depth check when present.
	if verify.ResourceID != nil {
		if err := validateValueSource(*verify.ResourceID); err != nil {
			return fmt.Errorf("verify.resource_id: %w", err)
		}
	}
	// Ensure register actually transmits both generated channel credentials to the provider.
	hasChannelID, hasChannelToken := registerHasChannelBindings(register)
	if !hasChannelID || !hasChannelToken {
		return errors.New("verify.mode \"channel_token\" requires register bindings for both ${webhook.channel_id} and ${webhook.channel_token}")
	}
	return nil
}

// registerHasChannelBindings scans register bindings for ${webhook.channel_id} and ${webhook.channel_token}.
func registerHasChannelBindings(register *OperationStep) (bool, bool) {
	var hasID, hasToken bool
	// Scan string bindings via ParseExpression so only canonical dynamic references satisfy the check.
	for _, binding := range register.Bindings {
		raw, ok := binding.Value.(string)
		if !ok {
			continue
		}
		expr, err := ParseExpression(raw)
		if err != nil || expr.Kind != SourceWebhook {
			continue
		}
		// Track presence of the two required per-subscription channel fields.
		if expr.Field == WebhookFieldChannelID {
			hasID = true
		}
		if expr.Field == WebhookFieldChannelToken {
			hasToken = true
		}
	}
	return hasID, hasToken
}

// validateIgnoreEvents checks bounded, unique handshake event names ignored at ingress.
func validateIgnoreEvents(events []string) error {
	// Cap list length to keep ingress checks O(1)-bounded.
	if len(events) > MaxIgnoreEvents {
		return fmt.Errorf("verify.ignore_events may contain at most %d entries", MaxIgnoreEvents)
	}
	seen := make(map[string]struct{}, len(events))
	for _, event := range events {
		// Reject blank or control-character event names.
		if !validRequiredText(event) {
			return errors.New("verify.ignore_events contains an invalid event name")
		}
		// Reject duplicates so canonical serialization stays deterministic.
		if _, exists := seen[event]; exists {
			return fmt.Errorf("verify.ignore_events contains duplicate event %q", event)
		}
		seen[event] = struct{}{}
	}
	return nil
}

// validateValueSource enforces the closed header/query/body selector grammar shared with signaturepolicy.
func validateValueSource(source signaturepolicy.ValueSource) error {
	// Header field extraction is only valid on header sources with bounded delimiters.
	if source.Field != nil {
		if string(source.Location) != "header" ||
			!sourceIdentifierPattern.MatchString(source.Field.Key) ||
			(source.Field.Separator != "," && source.Field.Separator != ";") ||
			(source.Field.Assignment != "=" && source.Field.Assignment != ":") {
			return errors.New("invalid header field extraction")
		}
	}
	// Enforce location-specific naming or JSON-path rules.
	switch string(source.Location) {
	case "header":
		if !headerNamePattern.MatchString(source.Name) || source.Path != "" {
			return errors.New("header source requires only a valid name")
		}
		return nil
	case "query":
		if !sourceIdentifierPattern.MatchString(source.Name) || source.Path != "" {
			return errors.New("query source requires only a valid name")
		}
		return nil
	case "body":
		if source.Name != "" || !jsonPathPattern.MatchString(source.Path) || len(source.Path) > MaxTextLength {
			return errors.New("body source requires only a bounded JSON path")
		}
		return nil
	default:
		return fmt.Errorf("source location %q is unsupported", source.Location)
	}
}

// validateRenewal verifies renewal strategy, TTL bounds, renew_before lead time, and strategy-specific fields.
func validateRenewal(renewal *RenewalConfig, scope Scope) error {
	// Non-expiring webhooks omit renewal configuration.
	if renewal == nil {
		return nil
	}
	// Bound requested TTL to prevent hot renewal loops or overly stale assumptions.
	if renewal.RequestedTTLSeconds < MinTTLSeconds || renewal.RequestedTTLSeconds > MaxTTLSeconds {
		return fmt.Errorf("renewal.requested_ttl_seconds must be between %d and %d", MinTTLSeconds, MaxTTLSeconds)
	}
	// When declared, default TTL must observe the same safe bounds.
	if renewal.DefaultTTLSeconds != 0 && (renewal.DefaultTTLSeconds < MinTTLSeconds || renewal.DefaultTTLSeconds > MaxTTLSeconds) {
		return fmt.Errorf("renewal.default_ttl_seconds must be between %d and %d", MinTTLSeconds, MaxTTLSeconds)
	}
	// Renew lead time must be strictly positive and strictly smaller than the minimum effective TTL.
	minTTL := effectiveMinTTL(renewal.RequestedTTLSeconds, renewal.DefaultTTLSeconds)
	if renewal.RenewBeforeSeconds <= 0 || renewal.RenewBeforeSeconds >= minTTL {
		return fmt.Errorf("renewal.renew_before_seconds must be > 0 and < %d", minTTL)
	}
	// Strategy determines whether renew_step or recreate grace_window_seconds applies.
	switch renewal.Strategy {
	case RenewalPatch:
		return validatePatchRenewal(renewal, scope)
	case RenewalRecreate:
		return validateRecreateRenewal(renewal)
	default:
		return fmt.Errorf("renewal.strategy %q is unsupported", renewal.Strategy)
	}
}

// effectiveMinTTL returns the smaller of requested and default TTL when default TTL is set.
func effectiveMinTTL(requested, fallback int64) int64 {
	// Use the smaller TTL so renew_before_seconds never exceeds the shorter channel lifetime.
	if fallback > 0 && fallback < requested {
		return fallback
	}
	return requested
}

// validatePatchRenewal requires renew_step and forbids recreate-only grace windows.
func validatePatchRenewal(renewal *RenewalConfig, scope Scope) error {
	// Patch strategy extends subscriptions in place and therefore requires renew_step.
	if renewal.RenewStep == nil {
		return errors.New("renewal.strategy \"patch\" requires renew_step")
	}
	// Grace windows apply only to dual-channel recreate cutover, never in-place patches.
	if renewal.GraceWindowSeconds != 0 {
		return errors.New("renewal.strategy \"patch\" cannot set grace_window_seconds")
	}
	return validateStep(renewal.RenewStep, scope, "renewal.renew_step")
}

// validateRecreateRenewal forbids renew_step and enforces grace window bounds.
func validateRecreateRenewal(renewal *RenewalConfig) error {
	// Recreate strategy uses register to open a replacement channel and forbids renew_step.
	if renewal.RenewStep != nil {
		return errors.New("renewal.strategy \"recreate\" forbids renew_step")
	}
	// Bound grace window to guarantee safe cutover without keeping superseded channels open indefinitely.
	if renewal.GraceWindowSeconds < MinGraceWindowSeconds || renewal.GraceWindowSeconds > MaxGraceWindowSeconds {
		return fmt.Errorf("renewal.grace_window_seconds must be between %d and %d", MinGraceWindowSeconds, MaxGraceWindowSeconds)
	}
	return nil
}

// validateHydrate validates post-ping delta hydration step, paging bounds, cursor persistence, and delivery mode.
func validateHydrate(hydrate *HydrateConfig, scope Scope) error {
	// Providers that deliver complete event payloads directly omit hydration.
	if hydrate == nil {
		return nil
	}
	// Hydrate step must execute a valid pinned operation with scope-compatible bindings.
	if err := validateStep(&hydrate.Step, scope, "hydrate.step"); err != nil {
		return err
	}
	// ItemsPath is required so the hydration worker knows where delta items live in the response.
	if !validRequiredText(hydrate.ItemsPath) {
		return errors.New("hydrate.items_path is required")
	}
	// DeliveryMode must explicitly choose fan_out or batch emission.
	if hydrate.DeliveryMode != HydrateFanOut && hydrate.DeliveryMode != HydrateBatch {
		return fmt.Errorf("hydrate.delivery_mode %q is unsupported", hydrate.DeliveryMode)
	}
	// Per-ping page cap protects workers from runaway pagination loops.
	if hydrate.MaxPagesPerPing < 1 || hydrate.MaxPagesPerPing > MaxPagesPerPingCap {
		return fmt.Errorf("hydrate.max_pages_per_ping must be between 1 and %d", MaxPagesPerPingCap)
	}
	// Pagination token extraction and parameter binding must either both be set or both omitted.
	if err := validateHydratePagingAndCursor(hydrate); err != nil {
		return err
	}
	// Event name overrides must be bounded printable text when provided.
	if !validOptionalText(hydrate.EventNamePath) || !validOptionalText(hydrate.FallbackEventName) {
		return errors.New("hydrate event_name_path or fallback_event_name is invalid")
	}
	return nil
}

// validateHydratePagingAndCursor verifies pagination and cursor persistence field pairs.
func validateHydratePagingAndCursor(hydrate *HydrateConfig) error {
	// Require both next_page_token_path and page_token_binding whenever multi-page hydration is configured.
	if (hydrate.NextPageTokenPath == "") != (hydrate.PageTokenBinding == "") {
		return errors.New("hydrate.next_page_token_path and hydrate.page_token_binding must be set together")
	}
	// Validate bounded text on pagination fields when present.
	if !validOptionalText(hydrate.NextPageTokenPath) || !validOptionalText(hydrate.PageTokenBinding) {
		return errors.New("hydrate pagination path or binding is invalid")
	}
	// Require both new_cursor_path and cursor_state_key whenever cursor advancement is configured.
	if (hydrate.NewCursorPath == "") != (hydrate.CursorStateKey == "") {
		return errors.New("hydrate.new_cursor_path and hydrate.cursor_state_key must be set together")
	}
	// Validate cursor extraction path and target state key syntax when present.
	if hydrate.NewCursorPath != "" {
		if !validRequiredText(hydrate.NewCursorPath) {
			return errors.New("hydrate.new_cursor_path is invalid")
		}
		if !lifecycleKeyPattern.MatchString(hydrate.CursorStateKey) {
			return errors.New("hydrate.cursor_state_key is invalid")
		}
	}
	return nil
}

// validateLiteralValue admits only safe scalar or string-array literals for non-expression values.
func validateLiteralValue(value any, field string) error {
	// Reject composite maps/structs so request bodies stay explicit per-field bindings.
	switch typed := value.(type) {
	case string:
		return validateStringLiteral(typed, field)
	case bool:
		return nil
	case int, int64, uint, uint64:
		return nil
	case float64:
		// Reject NaN/Inf because they cannot serialize cleanly as canonical JSON.
		if math.IsNaN(typed) || math.IsInf(typed, 0) {
			return fmt.Errorf("%s must be a finite number", field)
		}
		return nil
	case []string, []any:
		return validateStringSliceLiteral(typed, field)
	default:
		return fmt.Errorf("%s has unsupported literal type", field)
	}
}

// validateStringLiteral verifies a plain literal string contains no control characters or expression syntax.
func validateStringLiteral(value any, field string) error {
	str, ok := value.(string)
	// Reject non-string values when a string literal is required.
	if !ok {
		return fmt.Errorf("%s must be a string", field)
	}
	// Reject control characters and oversized values.
	if len(str) > MaxTextLength || strings.ContainsAny(str, "\r\n\x00") {
		return fmt.Errorf("%s is invalid", field)
	}
	expr, err := ParseExpression(str)
	// Defaults and slice items must remain pure literals, never unresolved runtime expressions.
	if err != nil || expr.Kind != SourceLiteral {
		return fmt.Errorf("%s must be a literal string without expressions", field)
	}
	return nil
}

// validateStringSliceLiteral admits []string or JSON-decoded []any containing only literal strings.
func validateStringSliceLiteral(value any, field string) error {
	// Support both native Go []string and JSON/YAML-decoded []any slices.
	switch slice := value.(type) {
	case []string:
		for _, item := range slice {
			if err := validateStringLiteral(item, field); err != nil {
				return err
			}
		}
		return nil
	case []any:
		for _, item := range slice {
			if err := validateStringLiteral(item, field); err != nil {
				return err
			}
		}
		return nil
	default:
		return fmt.Errorf("%s must be a list of strings", field)
	}
}

// isIntegerLiteral reports whether value represents a finite whole integer across JSON and YAML decoders.
func isIntegerLiteral(value any) bool {
	// YAML decodes integers as int/int64 while encoding/json decodes numbers into any as float64.
	switch typed := value.(type) {
	case int, int64, uint, uint64:
		return true
	case float64:
		return !math.IsNaN(typed) && !math.IsInf(typed, 0) && math.Trunc(typed) == typed
	default:
		return false
	}
}

// validRequiredText reports whether value is non-empty bounded printable text.
func validRequiredText(value string) bool {
	return value != "" && len(value) <= MaxTextLength && !strings.ContainsAny(value, "\r\n\x00")
}

// validOptionalText reports whether value is either empty or bounded printable text.
func validOptionalText(value string) bool {
	return value == "" || validRequiredText(value)
}
