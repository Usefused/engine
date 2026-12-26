package sandbox

import "github.com/google/uuid"

// TerminateMCPSessionsForApp closes every local transport session for one
// immutable app version. Cluster-wide token revocation uses the separate,
// versioned invalidation fan-out because it has a different identity boundary.
func TerminateMCPSessionsForApp(appID string) int {
	return terminateMatchingMCPSessions("app_deactivated", func(sess *mcpSession) bool {
		return sess.appID == appID
	})
}

// MCPSessionTokenInvalidator joins the token-invalidation fan-out without
// changing its wire contract or exposing bearer material to subscribers.
type MCPSessionTokenInvalidator struct{}

func (MCPSessionTokenInvalidator) InvalidateToken(tokenID uuid.UUID) int {
	return terminateMatchingMCPSessions("token_revoked", func(sess *mcpSession) bool {
		return sess.tokenID == tokenID
	})
}

// RegisterMCPSessionForTest inserts a minimal live session entry for cross-package
// lifecycle tests and returns a cleanup callback.
func RegisterMCPSessionForTest(appID, sessionID string, onCancel func()) func() {
	sess := &mcpSession{
		appID:     appID,
		sessionID: sessionID,
		cancel:    onCancel,
	}
	mcpSessions.Lock()
	mcpSessions.m[sessionID] = sess
	mcpSessions.Unlock()
	return func() {
		mcpSessions.Lock()
		// Remove only the exact session inserted by this helper so unrelated test state is preserved.
		if current, exists := mcpSessions.m[sessionID]; exists && current == sess {
			delete(mcpSessions.m, sessionID)
		}
		mcpSessions.Unlock()
	}
}

func terminateMatchingMCPSessions(reason string, matches func(*mcpSession) bool) int {
	var sessionIDs []string
	mcpSessions.RLock()
	for sessionID, sess := range mcpSessions.m {
		if matches(sess) {
			sessionIDs = append(sessionIDs, sessionID)
		}
	}
	mcpSessions.RUnlock()
	// Termination takes the write lock, so collect under the read lock and act
	// afterwards rather than upgrading a lock while iterating shared state.
	for _, sessionID := range sessionIDs {
		terminateMCPSession(sessionID, reason)
	}
	return len(sessionIDs)
}
