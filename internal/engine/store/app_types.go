package store

// AppKind identifies the persisted Capability App family kind on the clean v1 schema.
type AppKind string

const (
	// AppKindUnifiedApp is the sole persisted Capability App family kind.
	AppKindUnifiedApp AppKind = "unified_app"
)

// Valid admits only persisted Capability App families on the clean v1 schema.
func (kind AppKind) Valid() bool {
	// Reject legacy draft SDK and MCP kinds unconditionally.
	return kind == AppKindUnifiedApp
}

// String returns the canonical SQL value for AppKind.
func (kind AppKind) String() string {
	return string(kind)
}

// AppStatus is the persisted state of an exact immutable Capability App version.
// Deactivated versions are deleted and represented by a tombstone row.
type AppStatus string

const (
	AppStatusActive     AppStatus = "active"
	AppStatusDeprecated AppStatus = "deprecated"
)

// Valid admits only runnable Capability App version lifecycle statuses.
func (status AppStatus) Valid() bool {
	// Clean-slate v1 Capability Apps are compiled synchronously before commit, so no building state exists.
	switch status {
	case AppStatusActive, AppStatusDeprecated:
		return true
	default:
		return false
	}
}

// Runnable reports whether an immutable Capability App version may serve traffic.
func (status AppStatus) Runnable() bool {
	return status == AppStatusActive || status == AppStatusDeprecated
}

// String returns the canonical SQL value for AppStatus.
func (status AppStatus) String() string {
	return string(status)
}

// AppFamilyQuotaUsage is the single-row entitlement projection for one
// account, adapter, and target family identity.
type AppFamilyQuotaUsage struct {
	CurrentInvokable int
	TargetInvokable  bool
}

// HasSameBinding compares the immutable ownership and language bound to a Capability App family.
func (family AppFamily) HasSameBinding(other AppFamily) bool {
	return family.TargetLanguage == other.TargetLanguage &&
		family.OwnerSubjectID == other.OwnerSubjectID &&
		family.OwnerTeamID == other.OwnerTeamID
}
