package fusedobject

import "testing"

// TestValidateStableOperationKeyAcceptsCanonicalForms verifies every supported protocol key grammar.
func TestValidateStableOperationKeyAcceptsCanonicalForms(t *testing.T) {
	validKeys := []string{
		"rest:GET:/drive/v3/files/{}",
		"rest:POST:/v1/projects/{}:cancel",
		"rest:MKCOL:/dav/items",
		"rest:PropFind:/dav/items",
		"graphql:query:ListInvoices",
		"graphql:mutation:CreateInvoice",
		"graphql:subscription:InvoiceUpdated",
		"mcp:tool:create_issue",
		"mcp:prompt:foo",
		"mcp:resource:bar",
		"a2a:action:sendMessage",
		"a2a:action:getTask",
		"a2a:action:cancelTask",
		"bridge:default:crm:syncContacts",
	}
	for _, key := range validKeys {
		// Every canonical protocol key must validate cleanly.
		if err := ValidateStableOperationKey(key); err != nil {
			t.Fatalf("ValidateStableOperationKey(%q) unexpected error: %v", key, err)
		}
	}
}

// TestValidateStableOperationKeyRejectsInvalidForms verifies malformed, unsafe, and unknown keys fail closed.
func TestValidateStableOperationKeyRejectsInvalidForms(t *testing.T) {
	invalidKeys := []string{
		"",
		"   ",
		"rest:GET:/ok ",
		" rest:GET:/ok",
		"rest:GET:/a b",
		"rest:GET:/ok\n",
		"rest:GET:/ok\r",
		"rest:GET:/ok\x00",
		"rest",
		"rest::/path",
		"rest:GET:",
		"rest:GET:relative/path",
		"rest:get:/users",
		"rest:Post:/users",
		"rest:delete:/users/{}",
		"rest:query:/search",
		"graphql:read:ListInvoices",
		"graphql:query:",
		"graphql:query:a:b",
		"mcp:unknown:foo",
		"mcp:tool:",
		"mcp:tool:a:b",
		"a2a:task:getTask",
		"a2a:action:listTasks",
		"a2a:action:",
		"a2a:action:sendMessage:extra",
		"bridge:default:crm",
		"bridge::crm:op",
		"bridge:default::op",
		"bridge:default:crm:",
		"bridge:default:crm:op:extra",
		"soap:action:GetInvoice",
		"REST:GET:/users",
	}
	for _, key := range invalidKeys {
		// Every malformed or unsupported key must be rejected.
		if err := ValidateStableOperationKey(key); err == nil {
			t.Fatalf("ValidateStableOperationKey(%q) = nil, want error", key)
		}
	}
}
