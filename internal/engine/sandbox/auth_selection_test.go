package sandbox

import (
	"testing"

	"github.com/Usefused/engine/internal/shared/authrouting"
	"github.com/Usefused/engine/internal/shared/fusedobject"
)

// TestStaticSecretKeysForMTLS documents the bucket secret contract for
// transport credentials: one selected auth prefix, two exact service-scoped keys.
func TestStaticSecretKeysForMTLS(t *testing.T) {
	got := staticSecretKeysForAuth(fusedobject.AuthConfig{Name: "clientCert", Type: "mutualTLS"})

	want := []string{"clientCert_cert", "clientCert_key"}
	if len(got) != len(want) {
		t.Fatalf("got keys %#v, want %#v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got keys %#v, want %#v", got, want)
		}
	}
}

func TestOrderedStaticSecretAlternativesKeepsMTLSWithConnectedOAuth(t *testing.T) {
	auths := fusedobject.AuthConfigs{
		{Name: "oauthAuth", Type: "oauth2"},
		{Name: "clientCertificate", Type: "mutualTLS"},
	}
	requirements := authrouting.Requirements{{Schemes: []authrouting.Requirement{
		{Scheme: "oauthAuth"}, {Scheme: "clientCertificate"},
	}}}
	credentials := map[string]any{
		"fused_auth_type": "oauth", "fused_auth_name": "oauthAuth", "fused_end_user_ref": "customer-42",
	}
	alternatives, err := orderedStaticSecretAlternatives(auths, requirements, credentials)
	if err != nil {
		t.Fatal(err)
	}
	if len(alternatives) != 1 || len(alternatives[0].Required) != 2 || alternatives[0].Required[0] != "clientCertificate_cert" || alternatives[0].Required[1] != "clientCertificate_key" {
		t.Fatalf("OAuth+mTLS static material = %#v", alternatives)
	}
}

func TestOrderedStaticSecretAlternativesKeepsEveryAPIKeyInANDSet(t *testing.T) {
	auths := fusedobject.AuthConfigs{{Name: "apiKey", Type: "apiKey"}, {Name: "apiToken", Type: "apiKey"}}
	requirements := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "apiKey"}, {Scheme: "apiToken"}}}}
	alternatives, err := orderedStaticSecretAlternatives(auths, requirements, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(alternatives) != 1 || len(alternatives[0].Required) != 2 || alternatives[0].Required[0] != "apiKey" || alternatives[0].Required[1] != "apiToken" {
		t.Fatalf("API key AND token material = %#v", alternatives)
	}
}

// TestOrderedStaticSecretAlternativesPinsExactAuthIdentity proves runtime SQL
// receives key ownership and family instead of inferring either from prefixes.
func TestOrderedStaticSecretAlternativesPinsExactAuthIdentity(t *testing.T) {
	auths := fusedobject.AuthConfigs{
		{Name: "api", Type: "apiKey"},
		{Name: "apiToken", Type: "apiKey"},
		{Name: "bearerToken", Type: "http", Scheme: "bearer"},
	}
	requirements := authrouting.Requirements{{Schemes: []authrouting.Requirement{{Scheme: "api"}, {Scheme: "apiToken"}, {Scheme: "bearerToken"}}}}
	alternatives, err := orderedStaticSecretAlternatives(auths, requirements, nil)
	// The reference metadata must be derived from the same reviewed alternative.
	if err != nil {
		t.Fatal(err)
	}
	// Similar prefixes remain distinct and every key is locked to the reviewed family.
	if len(alternatives) != 1 || alternatives[0].AuthNames["api"] != "api" || alternatives[0].AuthNames["apiToken"] != "apiToken" ||
		alternatives[0].AuthTypes["api"] != "api_key" || alternatives[0].AuthTypes["apiToken"] != "api_key" ||
		alternatives[0].AuthTypes["bearerToken"] != "bearer" {
		t.Fatalf("exact auth-identity bindings = %#v", alternatives)
	}
}

// TestBasicSecretKeysNeededDefaultsOmittedModeToRequired keeps bucket lookup aligned with standard Basic dispatch.
func TestBasicSecretKeysNeededDefaultsOmittedModeToRequired(t *testing.T) {
	auth := fusedobject.AuthConfig{Name: "basicAuth", Type: "http", Scheme: "basic"}
	required, optional, valid := basicSecretKeysNeeded(auth, map[string]any{"basicAuth_username": "alice"})
	// Omitted mode must request the password instead of accepting a username-only credential set.
	if !valid || len(optional) != 0 || len(required) != 1 || required[0] != "basicAuth_password" {
		t.Fatalf("omitted Basic requirements = required %#v optional %#v valid %v", required, optional, valid)
	}
}

// TestValidateBasicModeAcceptsOnlyOmissionOrReviewedModes keeps compatibility narrow at snapshot admission.
func TestValidateBasicModeAcceptsOnlyOmissionOrReviewedModes(t *testing.T) {
	omitted := fusedobject.AuthConfig{Name: "basicAuth", Type: "http", Scheme: "basic"}
	if err := validateBasicMode(omitted); err != nil {
		t.Fatalf("omitted Basic mode was rejected: %v", err)
	}
	invalid := omitted
	invalid.BasicPasswordMode = "unknown"
	// An explicit unknown value is different from omission and must remain invalid.
	if err := validateBasicMode(invalid); err == nil {
		t.Fatal("unknown Basic mode was accepted")
	}
}

func TestConnectedAuthResolutionRequiredKeepsAnonymousCallsAnonymous(t *testing.T) {
	anonymous := authrouting.Requirements{{Schemes: []authrouting.Requirement{}}}
	if connectedAuthResolutionRequired("customer-42", map[string]any{}, anonymous) {
		t.Fatal("end-user context alone must not authenticate an anonymous operation")
	}
	if !connectedAuthResolutionRequired("customer-42", map[string]any{"fused_auth_type": "oauth"}, anonymous) {
		t.Fatal("an explicit per-call OAuth selector must remain authoritative")
	}
	if connectedAuthResolutionRequired("customer-42", map[string]any{"fused_auth_type": "api_key"}, anonymous) {
		t.Fatal("a static selector must not trigger connected-auth lookup")
	}
}
