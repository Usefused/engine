package oidcverify

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strconv"
	"strings"
)

const (
	// OpEq checks strict JSON scalar equality (string, bool, or exact 64-bit integer).
	OpEq = "eq"

	// OpIn checks strict JSON scalar membership in a bounded literal set (1..64 entries).
	OpIn = "in"

	// OpContains checks strict JSON scalar membership in an array-valued claim.
	OpContains = "contains"

	// OpPrefix checks exact string prefix matching with a mandatory trailing hierarchical delimiter.
	OpPrefix = "prefix"

	// OpExists checks that a claim is present and non-empty.
	OpExists = "exists"

	// MaxClaimRules caps the number of declarative claim predicates per trust binding.
	MaxClaimRules = 32

	// MaxClaimPathDepth caps nested JSON object traversal depth for path rules.
	MaxClaimPathDepth = 8

	// MaxInRuleValues caps the literal set size for the "in" operator.
	MaxInRuleValues = 64

	// maxSafeFloat64Int is 2^53 - 1, the largest exact integer representable in IEEE 754 float64.
	maxSafeFloat64Int = 9007199254740991

	// githubActionsIssuer is the canonical GitHub Actions OIDC issuer URL.
	githubActionsIssuer = "https://token.actions.githubusercontent.com"

	// gcpOIDCIssuer is the canonical Google / GCP Workload Identity OIDC issuer URL.
	gcpOIDCIssuer = "https://accounts.google.com"

	// entraIDHost is the Microsoft Entra ID issuer hostname requiring strict tenant pinning.
	entraIDHost = "login.microsoftonline.com"

	// k8sServiceAccountSubPrefix identifies Kubernetes projected ServiceAccount subject claims.
	k8sServiceAccountSubPrefix = "system:serviceaccount:"

	// k8sSystemSubPrefix catches broader Kubernetes system-subject prefix patterns (e.g. "system:") so they cannot bypass namespace+serviceaccount pinning.
	k8sSystemSubPrefix = "system:"
)

var (
	// ErrInvalidClaimRule indicates a syntactically or semantically invalid ClaimRule.
	ErrInvalidClaimRule = errors.New("invalid claim rule")

	// ErrUnsafeTrustBinding indicates trust-binding rules failed anti-confused-deputy guardrails.
	ErrUnsafeTrustBinding = errors.New("trust binding violates anti-confused-deputy policy")

	// ErrClaimRuleNotMatched indicates one or more claim predicates failed against verified JWT claims.
	ErrClaimRuleNotMatched = errors.New("OIDC assertion claims did not satisfy trust binding rules")
)

// strongIdentityClaims lists top-level claims accepted as strong workload/identity pins under the universal baseline.
var strongIdentityClaims = map[string]struct{}{
	"sub":                 {},
	"azp":                 {},
	"appid":               {},
	"client_id":           {},
	"cid":                 {},
	"oid":                 {},
	"email":               {},
	"repository_id":       {},
	"repository_owner_id": {},
	"repository":          {},
	"job_workflow_ref":    {},
	"kubernetes.io/serviceaccount/service-account.name": {},
}

// ClaimRule expresses one non-regex declarative predicate over verified OIDC JWT claims.
type ClaimRule struct {
	Claim  string   `json:"claim,omitempty"`
	Path   []string `json:"path,omitempty"`
	Op     string   `json:"op"`
	Value  any      `json:"value,omitempty"`
	Values []any    `json:"values,omitempty"`
}

// claimRuleWire mirrors ClaimRule to decode JSON with UseNumber and DisallowUnknownFields cleanly.
type claimRuleWire struct {
	Claim  string   `json:"claim,omitempty"`
	Path   []string `json:"path,omitempty"`
	Op     string   `json:"op"`
	Value  any      `json:"value,omitempty"`
	Values []any    `json:"values,omitempty"`
}

// UnmarshalJSON decodes a ClaimRule preserving exact json.Number integers and rejecting unknown JSON fields.
func (r *ClaimRule) UnmarshalJSON(data []byte) error {
	// Reject duplicate keys in the JSON rule object before decoding.
	if err := validateJSONObjectNoDuplicates(data); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidClaimRule, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	dec.DisallowUnknownFields()
	var wire claimRuleWire
	// Decode the rule object strictly.
	if err := dec.Decode(&wire); err != nil {
		return fmt.Errorf("%w: %v", ErrInvalidClaimRule, err)
	}
	// Reject trailing tokens after the JSON object.
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("%w: trailing JSON data", ErrInvalidClaimRule)
	}
	*r = ClaimRule(wire)
	return nil
}

// scalarKind classifies normalized JSON scalar values so cross-type coercion is impossible.
type scalarKind uint8

const (
	scalarInvalid scalarKind = iota
	scalarString
	scalarBool
	scalarInt64
)

// normalizedScalar holds a strictly typed JSON scalar for exact non-coercive comparisons.
type normalizedScalar struct {
	kind scalarKind
	s    string
	b    bool
	i    int64
}

// normalizeScalar converts a Go/JSON value into a strict scalar (string, bool, or exact int64) without coercive casting.
func normalizeScalar(val any) (normalizedScalar, bool) {
	// Dispatch strictly by exact Go type; never stringify ints/bools or parse numeric strings.
	switch v := val.(type) {
	case string:
		return normalizedScalar{kind: scalarString, s: v}, true
	case bool:
		return normalizedScalar{kind: scalarBool, b: v}, true
	case int:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case int8:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case int16:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case int32:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case int64:
		return normalizedScalar{kind: scalarInt64, i: v}, true
	case uint:
		// Guard against uint values exceeding signed int64 max.
		if uint64(v) > math.MaxInt64 {
			return normalizedScalar{}, false
		}
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case uint8:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case uint16:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case uint32:
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case uint64:
		// Guard against uint64 values exceeding signed int64 max.
		if v > math.MaxInt64 {
			return normalizedScalar{}, false
		}
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	case json.Number:
		// Require exact base-10 signed 64-bit integer syntax (reject floats/scientific notation).
		n, err := strconv.ParseInt(v.String(), 10, 64)
		if err != nil {
			return normalizedScalar{}, false
		}
		return normalizedScalar{kind: scalarInt64, i: n}, true
	case float64:
		// Reject fractional, NaN, Inf, or imprecise (>2^53-1) float64 values to preserve exact integer semantics.
		if math.IsNaN(v) || math.IsInf(v, 0) || math.Trunc(v) != v || math.Abs(v) > maxSafeFloat64Int {
			return normalizedScalar{}, false
		}
		return normalizedScalar{kind: scalarInt64, i: int64(v)}, true
	default:
		return normalizedScalar{}, false
	}
}

// scalarsEqual reports strict JSON type and value equality between two scalars.
func scalarsEqual(a, b any) bool {
	na, okA := normalizeScalar(a)
	nb, okB := normalizeScalar(b)
	// Fail immediately if either side is not a valid scalar or their JSON types differ.
	if !okA || !okB || na.kind != nb.kind {
		return false
	}
	// Compare values strictly within their identical scalar kind.
	switch na.kind {
	case scalarString:
		return na.s == nb.s
	case scalarBool:
		return na.b == nb.b
	case scalarInt64:
		return na.i == nb.i
	default:
		return false
	}
}

// ValidateClaimRule enforces target exclusivity, closed-set operators, strict scalar typing, and prefix delimiter safety.
func ValidateClaimRule(rule ClaimRule) error {
	// Validate that exactly one of claim or path is specified.
	if err := validateRuleTarget(rule); err != nil {
		return err
	}
	// Validate operator-specific operand constraints strictly (zero regex support).
	switch rule.Op {
	case OpEq, OpContains:
		// eq and contains take exactly one typed scalar in Value and must not set Values.
		if len(rule.Values) > 0 {
			return fmt.Errorf("%w: %s must not set values", ErrInvalidClaimRule, rule.Op)
		}
		if _, ok := normalizeScalar(rule.Value); !ok {
			return fmt.Errorf("%w: %s requires a scalar string, bool, or exact integer value", ErrInvalidClaimRule, rule.Op)
		}
		return nil
	case OpIn:
		// in takes 1..64 typed scalars in Values and must not set Value.
		if rule.Value != nil {
			return fmt.Errorf("%w: in must not set value", ErrInvalidClaimRule)
		}
		if len(rule.Values) == 0 || len(rule.Values) > MaxInRuleValues {
			return fmt.Errorf("%w: in requires between 1 and %d values", ErrInvalidClaimRule, MaxInRuleValues)
		}
		for _, v := range rule.Values {
			if _, ok := normalizeScalar(v); !ok {
				return fmt.Errorf("%w: in values must be scalar strings, bools, or exact integers", ErrInvalidClaimRule)
			}
		}
		return nil
	case OpPrefix:
		// prefix takes a non-empty string ending with a hierarchical delimiter (/, :, -, or .) to prevent boundary bugs.
		if len(rule.Values) > 0 {
			return fmt.Errorf("%w: prefix must not set values", ErrInvalidClaimRule)
		}
		s, ok := rule.Value.(string)
		if !ok || !isValidPrefixValue(s) {
			return fmt.Errorf("%w: prefix requires a non-empty string ending in '/', ':', '-', or '.'", ErrInvalidClaimRule)
		}
		return nil
	case OpExists:
		// exists takes no operand values.
		if rule.Value != nil || len(rule.Values) > 0 {
			return fmt.Errorf("%w: exists must not set value or values", ErrInvalidClaimRule)
		}
		return nil
	default:
		return fmt.Errorf("%w: unsupported operator %q", ErrInvalidClaimRule, rule.Op)
	}
}

// validateRuleTarget verifies that a ClaimRule targets either a literal top-level claim or a bounded nested path, never both.
func validateRuleTarget(rule ClaimRule) error {
	hasClaim := rule.Claim != ""
	hasPath := len(rule.Path) > 0
	// Require mutually exclusive claim vs. path target selection.
	if hasClaim == hasPath {
		return fmt.Errorf("%w: exactly one of claim or path must be set", ErrInvalidClaimRule)
	}
	// Reject whitespace-only or control-character claim keys.
	if hasClaim {
		if strings.TrimSpace(rule.Claim) == "" || containsControlChar(rule.Claim) {
			return fmt.Errorf("%w: claim name is invalid", ErrInvalidClaimRule)
		}
		return nil
	}
	// Enforce nested object traversal depth bounds (1..8).
	if len(rule.Path) > MaxClaimPathDepth {
		return fmt.Errorf("%w: path depth exceeds maximum %d", ErrInvalidClaimRule, MaxClaimPathDepth)
	}
	for _, seg := range rule.Path {
		// Reject empty, whitespace-only, or control-character path segments.
		if strings.TrimSpace(seg) == "" || containsControlChar(seg) {
			return fmt.Errorf("%w: path segment is invalid", ErrInvalidClaimRule)
		}
	}
	return nil
}

// isValidPrefixValue checks that a prefix string is non-empty, ends in '/', ':', '-', or '.', and is not solely delimiters.
func isValidPrefixValue(s string) bool {
	// Reject empty prefixes or prefixes containing control characters.
	if len(s) < 2 || containsControlChar(s) {
		return false
	}
	last := s[len(s)-1]
	// Require an explicit trailing boundary delimiter so "org/app" cannot match "org/app-evil".
	if last != '/' && last != ':' && last != '-' && last != '.' {
		return false
	}
	// Reject trivial delimiter-only prefixes such as "/" or "::" that would match nearly any claim.
	return strings.TrimRight(s, "/:-.") != ""
}

// ValidateTrustBindingRules enforces rule validity plus universal and provider-specific anti-confused-deputy guardrails.
func ValidateTrustBindingRules(issuer string, rules []ClaimRule) error {
	// Require 1..32 valid declarative rules per trust binding.
	if len(rules) == 0 || len(rules) > MaxClaimRules {
		return fmt.Errorf("%w: claim_rules must contain between 1 and %d rules", ErrUnsafeTrustBinding, MaxClaimRules)
	}
	for i, rule := range rules {
		// Every individual rule must pass structural and operator validation first.
		if err := ValidateClaimRule(rule); err != nil {
			return fmt.Errorf("rule[%d]: %w", i, err)
		}
	}
	// Universal baseline: every binding must pin at least one strong identity claim (never mere "exists").
	if !hasStrongIdentityConstraint(rules) {
		return fmt.Errorf("%w: binding must constrain at least one strong identity claim", ErrUnsafeTrustBinding)
	}

	normalizedIssuer := strings.TrimRight(strings.TrimSpace(issuer), "/")
	// Enforce GitHub Actions immutable numeric ID and repository/workflow guardrails.
	if normalizedIssuer == githubActionsIssuer {
		if err := validateGitHubActionsRules(rules); err != nil {
			return err
		}
	}
	// Enforce Microsoft Entra ID tenant-pinned issuer and principal claim guardrails.
	if isEntraIDIssuer(normalizedIssuer) {
		if err := validateEntraIDRules(normalizedIssuer, rules); err != nil {
			return err
		}
	}
	// Enforce GCP Workload Identity sub or verified-email guardrails.
	if normalizedIssuer == gcpOIDCIssuer {
		if err := validateGCPRules(rules); err != nil {
			return err
		}
	}
	// Enforce Kubernetes projected ServiceAccount namespace + serviceaccount pinning whenever K8s claims/sub are used.
	if isKubernetesBinding(rules) {
		if err := validateKubernetesRules(rules); err != nil {
			return err
		}
	}
	return nil
}

// hasStrongIdentityConstraint reports whether rules constrain at least one strong identity claim via eq, in, or prefix.
func hasStrongIdentityConstraint(rules []ClaimRule) bool {
	for _, r := range rules {
		// Mere existence checks ("exists") provide zero isolation against other tenants on the same issuer.
		if !isConstrainingOp(r.Op) {
			continue
		}
		// Match recognized top-level identity claims.
		if r.Claim != "" {
			if _, ok := strongIdentityClaims[r.Claim]; ok {
				return true
			}
		}
		// Match Kubernetes projected ServiceAccount nested name path.
		if pathEquals(r.Path, "kubernetes.io", "serviceaccount", "name") {
			return true
		}
	}
	return false
}

// isConstrainingOp reports whether op restricts a claim to specific value(s) rather than checking mere presence.
func isConstrainingOp(op string) bool {
	return op == OpEq || op == OpIn || op == OpPrefix
}

// isExactPinOp reports whether op pins a claim to exact enumerated scalar values (eq or in).
func isExactPinOp(op string) bool {
	return op == OpEq || op == OpIn
}

// validateGitHubActionsRules enforces immutable GitHub owner/repo ID pinning plus repo/workflow scoping.
func validateGitHubActionsRules(rules []ClaimRule) error {
	hasImmutableID := false
	hasRepoOrWorkflow := false
	for _, r := range rules {
		// GitHub Actions claims are top-level keys.
		if r.Claim == "" {
			continue
		}
		// Immutable numeric IDs must be pinned via exact eq or in (preventing org/repo rename takeovers).
		if (r.Claim == "repository_owner_id" || r.Claim == "repository_id") && isExactPinOp(r.Op) {
			hasImmutableID = true
		}
		// Require scoping to specific repository, repository_id, or job_workflow_ref.
		if (r.Claim == "repository" || r.Claim == "job_workflow_ref") && isConstrainingOp(r.Op) {
			hasRepoOrWorkflow = true
		}
		if r.Claim == "repository_id" && isExactPinOp(r.Op) {
			hasRepoOrWorkflow = true
		}
	}
	// Reject GitHub bindings missing immutable numeric owner/repo IDs or missing repo/workflow scoping.
	if !hasImmutableID || !hasRepoOrWorkflow {
		return fmt.Errorf("%w: GitHub Actions bindings must constrain repository_owner_id or repository_id AND at least one of repository, repository_id, or job_workflow_ref", ErrUnsafeTrustBinding)
	}
	return nil
}

// isEntraIDIssuer reports whether an issuer URL targets Microsoft Entra ID (login.microsoftonline.com).
func isEntraIDIssuer(issuer string) bool {
	parsed, err := url.Parse(issuer)
	// Ignore unparseable issuer strings here (handled by URL validation elsewhere).
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Hostname(), entraIDHost)
}

// validateEntraIDRules rejects multi-tenant Entra ID issuers (/common, /organizations, /consumers) and enforces identity pinning.
func validateEntraIDRules(issuer string, rules []ClaimRule) error {
	parsed, err := url.Parse(issuer)
	// Require a tenant-pinned path segment on login.microsoftonline.com.
	if err != nil {
		return fmt.Errorf("%w: invalid Microsoft Entra ID issuer", ErrUnsafeTrustBinding)
	}
	trimmedPath := strings.Trim(parsed.Path, "/")
	// Reject empty tenant path segments.
	if trimmedPath == "" {
		return fmt.Errorf("%w: Microsoft Entra ID issuer must be tenant-pinned", ErrUnsafeTrustBinding)
	}
	tenantSegment := strings.ToLower(strings.Split(trimmedPath, "/")[0])
	// Unconditionally reject multi-tenant Entra ID issuers to prevent cross-tenant token acceptance.
	if tenantSegment == "common" || tenantSegment == "organizations" || tenantSegment == "consumers" {
		return fmt.Errorf("%w: Microsoft Entra ID issuer must not use /%s", ErrUnsafeTrustBinding, tenantSegment)
	}
	for _, r := range rules {
		// Require exact identity pinning on sub, oid, azp, or appid.
		if isExactPinOp(r.Op) && (r.Claim == "sub" || r.Claim == "oid" || r.Claim == "azp" || r.Claim == "appid") {
			return nil
		}
	}
	return fmt.Errorf("%w: Microsoft Entra ID bindings must constrain sub, oid, azp, or appid", ErrUnsafeTrustBinding)
}

// validateGCPRules requires pinning either immutable sub OR both email AND email_verified == true.
func validateGCPRules(rules []ClaimRule) error {
	hasSub := false
	hasEmail := false
	hasVerifiedEmail := false
	for _, r := range rules {
		// Exact sub pin satisfies GCP Workload Identity anti-confused-deputy requirements.
		if r.Claim == "sub" && isExactPinOp(r.Op) {
			hasSub = true
		}
		// Exact email pin must be paired with email_verified == true.
		if r.Claim == "email" && isExactPinOp(r.Op) {
			hasEmail = true
		}
		// Enforce strict boolean true (never string "true") for email_verified.
		if r.Claim == "email_verified" && r.Op == OpEq {
			if b, ok := r.Value.(bool); ok && b {
				hasVerifiedEmail = true
			}
		}
	}
	// Accept either immutable sub or verified email identity.
	if hasSub || (hasEmail && hasVerifiedEmail) {
		return nil
	}
	return fmt.Errorf("%w: GCP bindings must constrain sub OR (email AND email_verified == true)", ErrUnsafeTrustBinding)
}

// isKubernetesBinding reports whether any rule references Kubernetes projected ServiceAccount claims or subjects.
func isKubernetesBinding(rules []ClaimRule) bool {
	for _, r := range rules {
		// Detect nested kubernetes.io object paths.
		if len(r.Path) > 0 && r.Path[0] == "kubernetes.io" {
			return true
		}
		// Detect legacy slash-delimited top-level kubernetes.io claims.
		if strings.HasPrefix(r.Claim, "kubernetes.io/") {
			return true
		}
		// Detect Kubernetes system-subject patterns (including broad "system:" prefixes) on sub rules so they cannot bypass namespace+serviceaccount pinning.
		if r.Claim == "sub" && (ruleHasStringPrefix(r, k8sServiceAccountSubPrefix) || ruleHasStringPrefix(r, k8sSystemSubPrefix)) {
			return true
		}
	}
	return false
}

// validateKubernetesRules requires pinning BOTH namespace and serviceaccount with zero wildcards.
func validateKubernetesRules(rules []ClaimRule) error {
	hasNamespace := false
	hasServiceAccount := false

	for _, r := range rules {
		// Reject any wildcard '*' in Kubernetes sub, namespace, or serviceaccount rules.
		if isK8sIdentityRule(r) && ruleContainsWildcard(r) {
			return fmt.Errorf("%w: Kubernetes trust bindings must not contain wildcards", ErrUnsafeTrustBinding)
		}
		// Check exact or prefixed system:serviceaccount:<ns>:<sa> subject rules.
		if r.Claim == "sub" {
			nsPinned, saPinned, err := inspectK8sSubRule(r)
			if err != nil {
				return err
			}
			hasNamespace = hasNamespace || nsPinned
			hasServiceAccount = hasServiceAccount || saPinned
		}
		// Check explicit Kubernetes namespace claims (nested or legacy top-level).
		if isK8sNamespaceRule(r) && isExactNonEmptyStringPin(r) {
			hasNamespace = true
		}
		// Check explicit Kubernetes serviceaccount name claims (nested or legacy top-level).
		if isK8sServiceAccountNameRule(r) && isExactNonEmptyStringPin(r) {
			hasServiceAccount = true
		}
	}

	// Both namespace and serviceaccount must be pinned to prevent cross-pod impersonation within a cluster.
	if !hasNamespace || !hasServiceAccount {
		return fmt.Errorf("%w: Kubernetes bindings must constrain BOTH namespace and serviceaccount without wildcards", ErrUnsafeTrustBinding)
	}
	return nil
}

// inspectK8sSubRule checks whether a Kubernetes sub rule pins namespace and/or serviceaccount without wildcards.
func inspectK8sSubRule(r ClaimRule) (bool, bool, error) {
	// Reject wildcards in any Kubernetes sub predicate.
	if ruleContainsWildcard(r) {
		return false, false, fmt.Errorf("%w: Kubernetes sub rule must not contain wildcards", ErrUnsafeTrustBinding)
	}
	// Exact eq/in sub rules pin both namespace and serviceaccount iff every value matches system:serviceaccount:<ns>:<sa>.
	if r.Op == OpEq || r.Op == OpIn {
		vals, ok := ruleStringValues(r)
		if !ok || len(vals) == 0 {
			return false, false, nil
		}
		for _, v := range vals {
			if !isExactK8sServiceAccountSub(v) {
				return false, false, nil
			}
		}
		return true, true, nil
	}
	// A prefix "system:serviceaccount:<ns>:" pins only the namespace (never the serviceaccount!).
	if r.Op == OpPrefix {
		s, ok := r.Value.(string)
		if ok && isK8sNamespaceSubPrefix(s) {
			return true, false, nil
		}
	}
	return false, false, nil
}

// isExactK8sServiceAccountSub checks that s is strictly "system:serviceaccount:<ns>:<sa>" with non-empty, wildcard-free segments.
func isExactK8sServiceAccountSub(s string) bool {
	parts := strings.Split(s, ":")
	// Require exact 4-segment Kubernetes ServiceAccount subject structure.
	if len(parts) != 4 || parts[0] != "system" || parts[1] != "serviceaccount" {
		return false
	}
	// Require non-empty namespace and serviceaccount segments free of wildcards.
	return parts[2] != "" && parts[3] != "" && !strings.Contains(parts[2], "*") && !strings.Contains(parts[3], "*")
}

// isK8sNamespaceSubPrefix checks whether s is strictly "system:serviceaccount:<ns>:" with a non-empty wildcard-free namespace.
func isK8sNamespaceSubPrefix(s string) bool {
	// Must start with system:serviceaccount: and end with ':'.
	if !strings.HasPrefix(s, k8sServiceAccountSubPrefix) || !strings.HasSuffix(s, ":") {
		return false
	}
	ns := strings.TrimSuffix(strings.TrimPrefix(s, k8sServiceAccountSubPrefix), ":")
	// Reject empty namespaces, nested colons, or wildcard characters.
	return ns != "" && !strings.Contains(ns, ":") && !strings.Contains(ns, "*")
}

// isK8sNamespaceRule reports whether r targets a Kubernetes namespace claim.
func isK8sNamespaceRule(r ClaimRule) bool {
	return pathEquals(r.Path, "kubernetes.io", "namespace") || r.Claim == "kubernetes.io/serviceaccount/namespace"
}

// isK8sServiceAccountNameRule reports whether r targets a Kubernetes serviceaccount name claim.
func isK8sServiceAccountNameRule(r ClaimRule) bool {
	return pathEquals(r.Path, "kubernetes.io", "serviceaccount", "name") || r.Claim == "kubernetes.io/serviceaccount/service-account.name"
}

// isK8sIdentityRule reports whether r targets Kubernetes sub, namespace, or serviceaccount name.
func isK8sIdentityRule(r ClaimRule) bool {
	return r.Claim == "sub" || isK8sNamespaceRule(r) || isK8sServiceAccountNameRule(r)
}

// isExactNonEmptyStringPin reports whether r uses eq/in with only non-empty, wildcard-free strings.
func isExactNonEmptyStringPin(r ClaimRule) bool {
	// Only eq and in count as exact value pins.
	if !isExactPinOp(r.Op) {
		return false
	}
	vals, ok := ruleStringValues(r)
	// Require at least one string value.
	if !ok || len(vals) == 0 {
		return false
	}
	for _, v := range vals {
		// Reject empty or wildcard-bearing pin values.
		if strings.TrimSpace(v) == "" || strings.Contains(v, "*") {
			return false
		}
	}
	return true
}

// ruleStringValues returns all string operand values of an eq, in, or prefix rule.
func ruleStringValues(r ClaimRule) ([]string, bool) {
	// Extract single string operand for eq/prefix or string slice for in.
	switch r.Op {
	case OpEq, OpPrefix:
		s, ok := r.Value.(string)
		if !ok {
			return nil, false
		}
		return []string{s}, true
	case OpIn:
		out := make([]string, 0, len(r.Values))
		for _, v := range r.Values {
			s, ok := v.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
}

// ruleHasStringPrefix reports whether any string operand in r starts with prefix.
func ruleHasStringPrefix(r ClaimRule, prefix string) bool {
	// Check single Value string if present.
	if s, ok := r.Value.(string); ok && strings.HasPrefix(s, prefix) {
		return true
	}
	for _, v := range r.Values {
		// Check each Values string element if present.
		if s, ok := v.(string); ok && strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// ruleContainsWildcard reports whether any string operand in r contains '*'.
func ruleContainsWildcard(r ClaimRule) bool {
	// Reject wildcard in Value.
	if s, ok := r.Value.(string); ok && strings.Contains(s, "*") {
		return true
	}
	for _, v := range r.Values {
		// Reject wildcard in any Values entry.
		if s, ok := v.(string); ok && strings.Contains(s, "*") {
			return true
		}
	}
	return false
}

// pathEquals reports whether path exactly matches the given segments.
func pathEquals(path []string, expected ...string) bool {
	// Length mismatch immediately eliminates path equality.
	if len(path) != len(expected) {
		return false
	}
	for i := range expected {
		// Every segment must match byte-for-byte.
		if path[i] != expected[i] {
			return false
		}
	}
	return true
}

// EvaluateClaimRules returns nil iff claims satisfy EVERY declarative predicate in rules.
func EvaluateClaimRules(claims map[string]any, rules []ClaimRule) error {
	// Fail closed on missing claims map or empty/oversized rule lists.
	if claims == nil || len(rules) == 0 || len(rules) > MaxClaimRules {
		return ErrClaimRuleNotMatched
	}
	for i, rule := range rules {
		// Defensively validate every rule prior to evaluation.
		if err := ValidateClaimRule(rule); err != nil {
			return fmt.Errorf("rule[%d]: %w", i, err)
		}
		val, found := resolveClaimTarget(claims, rule)
		// Missing target claims fail every operator including exists.
		if !found {
			return fmt.Errorf("%w: rule[%d] failed", ErrClaimRuleNotMatched, i)
		}
		// Never leak actual JWT claim values in error messages to protect PII and identity attributes.
		if !evaluateSingleRule(val, rule) {
			return fmt.Errorf("%w: rule[%d] failed", ErrClaimRuleNotMatched, i)
		}
	}
	return nil
}

// resolveClaimTarget extracts the value addressed by either a literal top-level claim or a nested object path.
func resolveClaimTarget(claims map[string]any, rule ClaimRule) (any, bool) {
	// Literal top-level lookup avoids dot-splitting ambiguity for keys like kubernetes.io/serviceaccount/namespace.
	if rule.Claim != "" {
		val, ok := claims[rule.Claim]
		return val, ok
	}
	var current any = claims
	for _, seg := range rule.Path {
		obj, ok := current.(map[string]any)
		// Stop traversing if an intermediate node is not a JSON object.
		if !ok {
			return nil, false
		}
		next, exists := obj[seg]
		// Stop traversing when any path key is absent.
		if !exists {
			return nil, false
		}
		current = next
	}
	return current, true
}

// evaluateSingleRule applies one validated ClaimRule operator against an extracted claim value.
func evaluateSingleRule(val any, rule ClaimRule) bool {
	// Dispatch strictly across the five closed-set non-regex operators.
	switch rule.Op {
	case OpEq:
		return scalarsEqual(val, rule.Value)
	case OpIn:
		for _, candidate := range rule.Values {
			// Match as soon as one allowed scalar equals val with strict JSON typing.
			if scalarsEqual(val, candidate) {
				return true
			}
		}
		return false
	case OpContains:
		return evalContainsRule(val, rule.Value)
	case OpPrefix:
		strVal, okVal := val.(string)
		prefix, okPrefix := rule.Value.(string)
		// Both claim and prefix must be strings (never coerce non-strings).
		return okVal && okPrefix && strings.HasPrefix(strVal, prefix)
	case OpExists:
		return isNonEmptyClaimValue(val)
	default:
		return false
	}
}

// evalContainsRule checks strict scalar membership in a JSON array claim (never matching substrings of strings).
func evalContainsRule(val, expected any) bool {
	// Support both standard JSON-decoded []any arrays and []string slices from in-memory callers.
	switch arr := val.(type) {
	case []any:
		for _, elem := range arr {
			if scalarsEqual(elem, expected) {
				return true
			}
		}
		return false
	case []string:
		for _, elem := range arr {
			if scalarsEqual(elem, expected) {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// isNonEmptyClaimValue reports whether a present claim value is non-nil and non-empty for strings, arrays, and objects.
func isNonEmptyClaimValue(val any) bool {
	// Null values do not satisfy exists.
	if val == nil {
		return false
	}
	// Require non-empty containers and strings; non-nil booleans and numbers count as present.
	switch v := val.(type) {
	case string:
		return v != ""
	case []any:
		return len(v) > 0
	case []string:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		_, ok := normalizeScalar(v)
		return ok
	}
}
