package fusedobject

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
)

const (
	// AfterHookKindPII identifies the built-in post-call PII tokenization hook kind.
	AfterHookKindPII = "pii"
	// AfterHookFailureBlock fails the call closed when a custom PII plugin service errors.
	AfterHookFailureBlock = "block"
	// AfterHookFailurePassthrough logs plugin errors and leaves the stage untouched.
	AfterHookFailurePassthrough = "passthrough"
	// MaxAfterHooksPerService bounds the ordered hook pipeline evaluated per service response.
	MaxAfterHooksPerService = 16
	// MaxAfterHookFieldsPerHook bounds static JSONPath entries within a single hook.
	MaxAfterHookFieldsPerHook = 128
	// MaxAfterHookPathBytes bounds individual JSONPath selector length to prevent pathological walks.
	MaxAfterHookPathBytes = 256

	maxAfterHookTargetBytes    = 128
	maxAfterHookVersionBytes   = 128
	maxAfterHookOperationBytes = 128
	maxAfterHookIndexDigits    = 10
)

// AfterHookPolicy declares one ordered Engine-local post-call hook entry.
// Hooks evaluate returned payloads inside Engine and must never be published to Registry contracts.
type AfterHookPolicy struct {
	Kind      string          `json:"kind" yaml:"kind"`
	MCPOnly   *bool           `json:"mcp_only,omitempty" yaml:"mcp_only,omitempty"`
	Fields    map[string]bool `json:"fields,omitempty" yaml:"fields,omitempty"`
	Service   string          `json:"service,omitempty" yaml:"service,omitempty"`
	OnFailure string          `json:"on_failure,omitempty" yaml:"on_failure,omitempty"`
}

// EffectiveMCPOnly returns whether this hook applies solely to MCP traffic (defaulting to true when unset).
func (h AfterHookPolicy) EffectiveMCPOnly() bool {
	// Defaulting nil to true protects agent context windows without changing direct REST responses unexpectedly.
	if h.MCPOnly == nil {
		return true
	}
	return *h.MCPOnly
}

// EffectiveOnFailure returns the failure mode for plugin service invocations (defaulting to fail-closed "block").
func (h AfterHookPolicy) EffectiveOnFailure() string {
	// Omitting on_failure must fail closed so PII plugin outages never silently leak raw values.
	if h.OnFailure == "" {
		return AfterHookFailureBlock
	}
	return h.OnFailure
}

// CloneAfterHookPolicies returns a deep copy of hooks so callers and caches cannot alias mutable fields.
func CloneAfterHookPolicies(hooks []AfterHookPolicy) []AfterHookPolicy {
	// Preserve nil for empty hook lists so unset and empty policies compare identically.
	if len(hooks) == 0 {
		return nil
	}
	cloned := make([]AfterHookPolicy, len(hooks))
	for i, hook := range hooks {
		item := AfterHookPolicy{
			Kind:      hook.Kind,
			Service:   hook.Service,
			OnFailure: hook.OnFailure,
		}
		// Copy optional bool pointer to avoid aliasing caller-owned booleans.
		if hook.MCPOnly != nil {
			mcpOnly := *hook.MCPOnly
			item.MCPOnly = &mcpOnly
		}
		// Copy non-empty field maps so mutations on one request never pollute cached policies.
		if len(hook.Fields) > 0 {
			fields := make(map[string]bool, len(hook.Fields))
			for path, marked := range hook.Fields {
				fields[path] = marked
			}
			item.Fields = fields
		}
		cloned[i] = item
	}
	return cloned
}

// EqualAfterHookPolicies compares two ordered hook lists semantically for plan-diff reconciliation.
// Omitted defaults (MCPOnly=nil vs true, OnFailure="" vs "block") and nil vs empty slices/maps compare equal.
func EqualAfterHookPolicies(a, b []AfterHookPolicy) bool {
	// Different pipeline lengths always represent a configuration change.
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		// Order, kind, effective transport scope, effective failure mode, and plugin target must all match.
		if a[i].Kind != b[i].Kind ||
			a[i].EffectiveMCPOnly() != b[i].EffectiveMCPOnly() ||
			a[i].EffectiveOnFailure() != b[i].EffectiveOnFailure() ||
			a[i].Service != b[i].Service {
			return false
		}
		// Compare static field maps while treating nil and empty maps as equivalent.
		if !equalAfterHookFields(a[i].Fields, b[i].Fields) {
			return false
		}
	}
	return true
}

// equalAfterHookFields reports whether two JSONPath mark maps contain identical key/boolean pairs.
func equalAfterHookFields(a, b map[string]bool) bool {
	// Reject mismatched map cardinality before iterating keys.
	if len(a) != len(b) {
		return false
	}
	for k, av := range a {
		bv, ok := b[k]
		// Every marked/unmarked JSONPath entry must exist with the same boolean value.
		if !ok || av != bv {
			return false
		}
	}
	return true
}

// ValidateAfterHookPolicies enforces bounds, hook kinds, JSONPath grammar, and Engine-service reference syntax.
func ValidateAfterHookPolicies(hooks []AfterHookPolicy) error {
	// Enforce an upper bound on stacked hooks to keep response-path evaluation predictable.
	if len(hooks) > MaxAfterHooksPerService {
		return fmt.Errorf("at most %d after_hooks are allowed", MaxAfterHooksPerService)
	}
	for i, hook := range hooks {
		// Validate each entry independently so callers get the exact failing index.
		if err := validateAfterHookPolicy(hook); err != nil {
			return fmt.Errorf("after_hooks[%d]: %w", i, err)
		}
	}
	return nil
}

// validateAfterHookPolicy validates a single AfterHookPolicy entry against v1 PII hook invariants.
func validateAfterHookPolicy(hook AfterHookPolicy) error {
	// Currently only the canonical "pii" hook kind is supported.
	if hook.Kind != AfterHookKindPII {
		return fmt.Errorf("unsupported kind %q (must be %q)", hook.Kind, AfterHookKindPII)
	}
	// Reject no-op hooks that declare neither static fields nor a custom PII plugin service.
	if len(hook.Fields) == 0 && hook.Service == "" {
		return errors.New("must specify non-empty fields, non-empty service, or both")
	}
	// Restrict failure modes to the closed set of supported policies.
	switch hook.OnFailure {
	case "", AfterHookFailureBlock, AfterHookFailurePassthrough:
	default:
		return fmt.Errorf("invalid on_failure %q (must be %q or %q)", hook.OnFailure, AfterHookFailureBlock, AfterHookFailurePassthrough)
	}
	// Enforce static field count and JSONPath syntax bounds when fields are present.
	if len(hook.Fields) > MaxAfterHookFieldsPerHook {
		return fmt.Errorf("fields has too many entries (max %d)", MaxAfterHookFieldsPerHook)
	}
	for path := range hook.Fields {
		// Reject malformed or unsafe JSONPath keys before persistence.
		if err := validateAfterHookJSONPath(path); err != nil {
			return fmt.Errorf("fields[%q]: %w", path, err)
		}
	}
	// Validate canonical Engine flat-catalog reference syntax when a custom PII service is configured.
	if hook.Service != "" {
		if _, _, _, err := ParseAfterHookServiceRef(hook.Service); err != nil {
			return fmt.Errorf("service %q: %w", hook.Service, err)
		}
	}
	return nil
}

// ParseAfterHookServiceRef parses a strict "<slug>[@<version>]:<operation>" reference for a workspace PII service.
// It rejects URLs, wildcards, whitespace, control characters, and empty components fail-closed.
func ParseAfterHookServiceRef(ref string) (targetSlug, versionPin, operation string, err error) {
	// Reject empty references immediately.
	if ref == "" {
		return "", "", "", errors.New("service reference is required")
	}
	// Reject any whitespace or ASCII control characters anywhere in the reference.
	if hasWhitespaceOrControl(ref) {
		return "", "", "", errors.New("service reference must not contain whitespace or control characters")
	}
	// Reject external URLs explicitly so custom PII hooks can only invoke Engine-registered services.
	if strings.Contains(ref, "://") {
		return "", "", "", errors.New("service reference must be a Fused workspace service (<slug>[@<version>]:<operation>), not a URL")
	}
	// Reject wildcards because PII hook dispatch must target one concrete operation.
	if strings.Contains(ref, "*") {
		return "", "", "", errors.New("service reference must not contain wildcards")
	}

	rawTarget, rawOp, hasColon := strings.Cut(ref, ":")
	// Require exactly one ':' separator dividing target[@version] and operation.
	if !hasColon || rawTarget == "" || rawOp == "" || strings.Contains(rawOp, ":") {
		return "", "", "", errors.New("service reference must have format <slug>[@<version>]:<operation>")
	}

	rawBase, rawVersion, hasAt := strings.Cut(rawTarget, "@")
	// Split '@' before lowercasing so target slugs normalize while case-sensitive prerelease tags stay intact.
	targetSlug = strings.ToLower(rawBase)
	// Enforce canonical flat-catalog target slug grammar.
	if !isValidAfterHookTargetSlug(targetSlug) {
		return "", "", "", errors.New("invalid service slug")
	}
	// Validate optional pinned version suffix strictly when '@' is present.
	if hasAt {
		if !isValidAfterHookVersionPin(rawVersion) {
			return "", "", "", errors.New("invalid service version pin")
		}
		versionPin = rawVersion
	}
	// Enforce concrete operation name grammar without path traversal.
	if !isValidAfterHookOperation(rawOp) {
		return "", "", "", errors.New("invalid operation name")
	}
	return targetSlug, versionPin, rawOp, nil
}

// validateAfterHookJSONPath checks that path conforms to the supported JSONPath subset
// ("$", ".prop", "..prop", "[*]", "[<non-negative-int>]") within byte and character bounds.
func validateAfterHookJSONPath(path string) error {
	// Reject empty or oversized paths before scanning segments.
	if len(path) == 0 || len(path) > MaxAfterHookPathBytes {
		return fmt.Errorf("JSONPath length must be between 1 and %d bytes", MaxAfterHookPathBytes)
	}
	// Reject whitespace and control bytes anywhere in the selector.
	if hasWhitespaceOrControl(path) {
		return errors.New("JSONPath must not contain whitespace or control characters")
	}
	// Every JSONPath expression must anchor at the root '$'.
	if path[0] != '$' {
		return errors.New("JSONPath must start with '$'")
	}
	for i := 1; i < len(path); {
		// Dispatch strictly on the two supported segment introducers ('.' / '..' or '[').
		switch path[i] {
		case '.':
			next, err := scanAfterHookDotSegment(path, i)
			// Abort immediately on empty or invalid property segments.
			if err != nil {
				return err
			}
			i = next
		case '[':
			next, err := scanAfterHookBracketSegment(path, i)
			// Abort immediately on unclosed or invalid array index/wildcard brackets.
			if err != nil {
				return err
			}
			i = next
		default:
			return fmt.Errorf("unexpected character %q at offset %d", path[i], i)
		}
	}
	return nil
}

// scanAfterHookDotSegment advances past ".prop" or "..prop" and validates the property identifier.
func scanAfterHookDotSegment(path string, start int) (int, error) {
	i := start + 1
	// Recognize recursive descent ("..") when a second dot immediately follows.
	if i < len(path) && path[i] == '.' {
		i++
	}
	propStart := i
	for i < len(path) && path[i] != '.' && path[i] != '[' {
		// Restrict property characters to safe JSON key tokens without filter syntax or punctuation.
		if !isAfterHookPathIdentByte(path[i]) {
			return 0, fmt.Errorf("invalid property character %q at offset %d", path[i], i)
		}
		i++
	}
	// Reject trailing dots ("$.", "$..") and consecutive triple dots ("$...a").
	if i == propStart {
		return 0, fmt.Errorf("empty property segment at offset %d", start)
	}
	return i, nil
}

// scanAfterHookBracketSegment advances past "[*]" or "[<non-negative-index>]" starting at '['.
func scanAfterHookBracketSegment(path string, start int) (int, error) {
	closeRel := strings.IndexByte(path[start+1:], ']')
	// Reject unclosed bracket segments.
	if closeRel < 0 {
		return 0, fmt.Errorf("unclosed '[' at offset %d", start)
	}
	inside := path[start+1 : start+1+closeRel]
	// Accept wildcard array traversal "[*]".
	if inside == "*" {
		return start + 1 + closeRel + 1, nil
	}
	// Otherwise require a bounded non-negative decimal array index.
	if len(inside) == 0 || len(inside) > maxAfterHookIndexDigits {
		return 0, fmt.Errorf("invalid bracket selector %q at offset %d", inside, start)
	}
	for j := 0; j < len(inside); j++ {
		// Reject negative signs, letters, or punctuation inside numeric index brackets.
		if inside[j] < '0' || inside[j] > '9' {
			return 0, fmt.Errorf("invalid array index %q at offset %d", inside, start)
		}
	}
	return start + 1 + closeRel + 1, nil
}

// isAfterHookPathIdentByte reports whether b is allowed inside a dot-delimited JSONPath property name.
func isAfterHookPathIdentByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '-'
}

// isValidAfterHookTargetSlug validates lowercase flat-catalog service slugs matching Engine runtime rules.
func isValidAfterHookTargetSlug(s string) bool {
	// Reject empty or oversized target slugs.
	if len(s) == 0 || len(s) > maxAfterHookTargetBytes {
		return false
	}
	// Target slugs must start with a lowercase alphanumeric character.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Allow only lowercase alphanumerics plus '-', '_', and '.' to prevent '/' or '@' injection.
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// isValidAfterHookVersionPin validates an optional "@<version>" pin suffix on a PII plugin service reference.
func isValidAfterHookVersionPin(s string) bool {
	// Reject empty, oversized, or path-traversal version pins.
	if len(s) == 0 || len(s) > maxAfterHookVersionBytes || strings.Contains(s, "..") {
		return false
	}
	// Version pins must begin with an alphanumeric character.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Permit semver, date tags, and prerelease/build identifiers while excluding delimiters like '@', '/', ':'.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '-' || c == '_' || c == '+') {
			return false
		}
	}
	return true
}

// isValidAfterHookOperation validates concrete operation names on the right side of ':'.
func isValidAfterHookOperation(s string) bool {
	// Reject empty, oversized, or path-traversal operation names.
	if len(s) == 0 || len(s) > maxAfterHookOperationBytes || strings.Contains(s, "..") {
		return false
	}
	// Operations must start with an alphanumeric character.
	if !((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z') || (s[0] >= '0' && s[0] <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		// Restrict remaining bytes to canonical flat-catalog operation characters.
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '/') {
			return false
		}
	}
	return true
}

// hasWhitespaceOrControl reports whether s contains any whitespace or ASCII control character.
func hasWhitespaceOrControl(s string) bool {
	for _, r := range s {
		// Reject all Unicode whitespace and ASCII C0/DEL control codes.
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return true
		}
	}
	return false
}
