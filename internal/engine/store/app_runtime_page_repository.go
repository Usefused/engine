package store

import (
	"context"
	"errors"
	"strings"

	"github.com/google/uuid"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
)

var ErrInvalidAppKind = errors.New("app kind must be unified_app")

type AppRuntimePageRepository interface {
	ListAuthorizedAppRuntimesByAccount(context.Context, uuid.UUID, accesscontrol.AuthorizedScope, string, int, int) ([]AppRuntime, int, error)
}

// normalizeAppKind validates read filters strictly to empty or Capability App kinds.
func normalizeAppKind(kind string) (string, bool) {
	// Reject legacy draft SDK and MCP kind filters fail-closed.
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "":
		return "", true
	case string(AppKindUnifiedApp):
		return AppKindUnifiedApp.String(), true
	default:
		return "", false
	}
}
