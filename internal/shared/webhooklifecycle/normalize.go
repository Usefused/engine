package webhooklifecycle

import (
	"strings"

	"github.com/Usefused/engine/internal/shared/signaturepolicy"
)

// Normalize canonicalizes whitespace, enum casing, and safe defaults before
// hashing, persistence, or validation.
func Normalize(config *Config) {
	// Nil lifecycle configs represent manual webhook handling and require no normalization.
	if config == nil {
		return
	}
	config.Scope = Scope(strings.ToLower(strings.TrimSpace(string(config.Scope))))
	normalizeInputs(config.Inputs)
	normalizeVerify(config.Verify)
	// Normalize every bounded prepare step while preserving declared execution order.
	for index := range config.Prepare {
		normalizeStep(&config.Prepare[index])
	}
	normalizeStep(&config.Register)
	normalizeRenewal(config.Renewal)
	normalizeStep(config.Unregister)
	normalizeHydrate(config.Hydrate)
}

// NormalizeAndValidate canonicalizes config and enforces all schema and invariant rules.
func NormalizeAndValidate(config *Config) error {
	Normalize(config)
	return Validate(config)
}

// NormalizeAndValidateWithContract canonicalizes config, enforces schema invariants,
// and verifies every referenced operation_id against a pinned service contract when complete.
func NormalizeAndValidateWithContract(config *Config, contract Contract) error {
	Normalize(config)
	return ValidateWithContract(config, contract)
}

// normalizeInputs canonicalizes input names, types, descriptions, and option values.
func normalizeInputs(inputs []InputField) {
	// Preserve caller declaration order while trimming spelling drift.
	for index := range inputs {
		inputs[index].Name = strings.TrimSpace(inputs[index].Name)
		inputs[index].Type = InputFieldType(strings.ToLower(strings.TrimSpace(string(inputs[index].Type))))
		inputs[index].Description = strings.TrimSpace(inputs[index].Description)
		// Trim option values without dropping duplicates so validation can still catch mistakes.
		for enumIndex := range inputs[index].Enum {
			inputs[index].Enum[enumIndex] = strings.TrimSpace(inputs[index].Enum[enumIndex])
		}
	}
}

// normalizeVerify canonicalizes verification mode, sources, and ignored handshake event names.
func normalizeVerify(verify *VerifyConfig) {
	// Omitted verify config inherits default incoming webhook verification.
	if verify == nil {
		return
	}
	verify.Mode = VerifyMode(strings.ToLower(strings.TrimSpace(string(verify.Mode))))
	normalizeValueSource(verify.ChannelID)
	normalizeValueSource(verify.ChannelToken)
	normalizeValueSource(verify.ResourceID)
	// Trim handshake event names so trailing spaces do not bypass ignore matching.
	for index := range verify.IgnoreEvents {
		verify.IgnoreEvents[index] = strings.TrimSpace(verify.IgnoreEvents[index])
	}
}

// normalizeValueSource trims location, header/query names, and body paths on one source selector.
func normalizeValueSource(source *signaturepolicy.ValueSource) {
	// Optional selectors remain nil when omitted.
	if source == nil {
		return
	}
	source.Location = signaturepolicy.ValueLocation(strings.ToLower(strings.TrimSpace(string(source.Location))))
	source.Name = strings.TrimSpace(source.Name)
	source.Path = strings.TrimSpace(source.Path)
	// Preserve exact header-field separator and assignment bytes while trimming key whitespace.
	if source.Field != nil {
		source.Field.Key = strings.TrimSpace(source.Field.Key)
	}
}

// normalizeStep canonicalizes one lifecycle hook step's operation ID, bindings, and extractions.
func normalizeStep(step *OperationStep) {
	// Optional steps such as unregister or renew_step remain nil when omitted.
	if step == nil {
		return
	}
	step.OperationID = strings.TrimSpace(step.OperationID)
	// Preserve declared binding order because callers review bindings top-to-bottom.
	for index := range step.Bindings {
		normalizeBinding(&step.Bindings[index])
	}
	normalizeExtract(step.Extract)
}

// normalizeBinding canonicalizes request location, parameter name, and dynamic expression spacing.
func normalizeBinding(binding *ParameterBinding) {
	binding.Location = strings.ToLower(strings.TrimSpace(binding.Location))
	binding.Name = strings.TrimSpace(binding.Name)
	// Trim surrounding whitespace only on dynamic ${...} tags so literal strings retain exact bytes.
	if raw, ok := binding.Value.(string); ok {
		trimmed := strings.TrimSpace(raw)
		// Canonicalize spaced tags like " ${webhook.channel_id} " without altering literal payloads.
		if strings.HasPrefix(trimmed, "${") && strings.HasSuffix(trimmed, "}") {
			binding.Value = trimmed
		}
	}
}

// normalizeExtract canonicalizes extraction paths, expiry format casing, and state map keys.
func normalizeExtract(extract *ResponseExtract) {
	// Steps without response capture omit extract entirely.
	if extract == nil {
		return
	}
	extract.RemoteIDPath = strings.TrimSpace(extract.RemoteIDPath)
	extract.ResourceIDPath = strings.TrimSpace(extract.ResourceIDPath)
	extract.ExpiresAtPath = strings.TrimSpace(extract.ExpiresAtPath)
	extract.ExpiresAtFormat = ExpiryFormat(strings.ToLower(strings.TrimSpace(string(extract.ExpiresAtFormat))))
	extract.SigningSecretPath = strings.TrimSpace(extract.SigningSecretPath)
	// Rebuild state_paths when present so trimmed keys never collide silently with untrimmed copies.
	if len(extract.StatePaths) > 0 {
		normalized := make(map[string]string, len(extract.StatePaths))
		for key, path := range extract.StatePaths {
			normalized[strings.TrimSpace(key)] = strings.TrimSpace(path)
		}
		extract.StatePaths = normalized
	}
}

// normalizeRenewal canonicalizes strategy casing, recreate grace default, and optional renew step.
func normalizeRenewal(renewal *RenewalConfig) {
	// Non-expiring webhooks omit renewal configuration.
	if renewal == nil {
		return
	}
	renewal.Strategy = RenewalStrategy(strings.ToLower(strings.TrimSpace(string(renewal.Strategy))))
	// Recreate rotation defaults to a 5-minute overlap window unless explicitly configured.
	if renewal.Strategy == RenewalRecreate && renewal.GraceWindowSeconds == 0 {
		renewal.GraceWindowSeconds = DefaultGraceWindowSeconds
	}
	normalizeStep(renewal.RenewStep)
}

// normalizeHydrate canonicalizes hydration paths, delivery mode, and default page cap.
func normalizeHydrate(hydrate *HydrateConfig) {
	// Push-payload providers omit post-ping hydration.
	if hydrate == nil {
		return
	}
	normalizeStep(&hydrate.Step)
	hydrate.ItemsPath = strings.TrimSpace(hydrate.ItemsPath)
	hydrate.NextPageTokenPath = strings.TrimSpace(hydrate.NextPageTokenPath)
	hydrate.PageTokenBinding = strings.TrimSpace(hydrate.PageTokenBinding)
	hydrate.NewCursorPath = strings.TrimSpace(hydrate.NewCursorPath)
	hydrate.CursorStateKey = strings.TrimSpace(hydrate.CursorStateKey)
	hydrate.DeliveryMode = HydrateDeliveryMode(strings.ToLower(strings.TrimSpace(string(hydrate.DeliveryMode))))
	hydrate.EventNamePath = strings.TrimSpace(hydrate.EventNamePath)
	hydrate.FallbackEventName = strings.TrimSpace(hydrate.FallbackEventName)
	// Default per-ping pagination cap prevents unbounded paging when callers omit max_pages_per_ping.
	if hydrate.MaxPagesPerPing == 0 {
		hydrate.MaxPagesPerPing = DefaultMaxPagesPerPing
	}
}
