package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"time"

	"github.com/Usefused/engine/internal/shared/agentcard"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

var ErrAgentUnavailable = errors.New("agent is unavailable or access is not permitted")
var ErrAgentConflict = errors.New("agent revision changed; review the current registration and try again")

// AgentStore exposes a live repository so credential and grant revocation cannot be hidden by app caches.
type AgentStore interface{ Agents() AgentRepository }

// AgentRepository separates registry persistence from transport and authenticated management policy.
type AgentRepository interface {
	List(context.Context, uuid.UUID) ([]models.AgentRegistration, error)
	Get(context.Context, uuid.UUID, uuid.UUID) (models.AgentRegistration, error)
	Save(context.Context, models.AgentRegistration, int64, uuid.UUID) (models.AgentRegistration, error)
	History(context.Context, uuid.UUID, uuid.UUID) ([]models.AgentRegistration, error)
	IssueToken(context.Context, uuid.UUID, models.AgentTokenMetadata, string) error
	Tokens(context.Context, uuid.UUID, uuid.UUID) ([]models.AgentTokenMetadata, error)
	RevokeToken(context.Context, uuid.UUID, uuid.UUID, uuid.UUID) error
	Authenticate(context.Context, string) (models.AgentCaller, error)
	SetGrant(context.Context, uuid.UUID, models.AgentGrant, uuid.UUID) error
	Grants(context.Context, uuid.UUID, uuid.UUID) ([]models.AgentGrant, error)
	Allowed(context.Context, models.AgentCaller, uuid.UUID) (bool, error)
	ResolveBindings(context.Context, uuid.UUID, uuid.UUID, map[string]models.AgentReference) ([]models.AgentBinding, error)
	ReadBindings(context.Context, uuid.UUID, uuid.UUID) ([]models.AgentBinding, error)
	BindObject(context.Context, models.AgentCaller, models.AgentRegistration, string, string) (string, error)
	ResolveObject(context.Context, models.AgentCaller, models.AgentRegistration, string, string) (string, error)
	Record(context.Context, models.AgentCaller, uuid.UUID, string, string) error
}

type postgresAgents struct{ db storeDatabase }

// validateAgentPublicationTx pins live authorization and reviewed routing through the app publication commit.
func validateAgentPublicationTx(ctx context.Context, tx pgx.Tx, accountID, familyID uuid.UUID, bindings []models.AgentBinding) error {
	for _, binding := range bindings {
		var hash string
		var revision int64
		err := tx.QueryRow(ctx, `SELECT a.binding_hash,a.revision FROM fused_registered_agents a JOIN fused_agent_grants g ON g.account_id=a.account_id AND g.target_id=a.id WHERE a.account_id=$1 AND a.id=$2 AND a.status='active' AND g.caller_kind='app' AND g.caller_id=$3 AND g.active FOR SHARE OF a,g`, accountID, binding.AgentID, familyID).Scan(&hash, &revision)
		// A revoked grant or changed card must not publish after earlier HTTP-level review succeeded.
		if err != nil || hash != binding.BindingHash || revision != binding.Revision {
			return ErrAgentUnavailable
		}
	}
	return nil
}

// Agents shares the existing database transaction boundary without introducing a registry cache.
func (s *postgresStore) Agents() AgentRepository { return &postgresAgents{db: s.db} }

// Agents deliberately bypasses caches for live authorization and credential lifecycle state.
func (s *cachedStore) Agents() AgentRepository {
	repository, ok := s.Store.(AgentStore)
	// Unsupported backing stores must not expose a permissive in-memory fallback.
	if !ok {
		return nil
	}
	return repository.Agents()
}

// scanAgent restores exact publisher bytes alongside the normalized registration record.
func scanAgent(row pgx.Row) (models.AgentRegistration, error) {
	var raw, source []byte
	var value models.AgentRegistration
	// Missing and inaccessible records share one runtime-safe error.
	if err := row.Scan(&raw, &source); err != nil {
		return value, err
	}
	// Corrupt records must fail before their routing or permissions are used.
	if err := json.Unmarshal(raw, &value); err != nil {
		return value, err
	}
	value.Card = source
	return value, nil
}

// Get limits every record lookup to the authenticated workspace account.
func (s *postgresAgents) Get(ctx context.Context, accountID, id uuid.UUID) (models.AgentRegistration, error) {
	value, err := scanAgent(s.db.QueryRow(ctx, `SELECT document,card_source FROM fused_registered_agents WHERE account_id=$1 AND id=$2`, accountID, id))
	value.AccountID = accountID
	return value, err
}

// List returns a bounded management catalogue; runtime discovery filters each entry through live authorization.
func (s *postgresAgents) List(ctx context.Context, accountID uuid.UUID) ([]models.AgentRegistration, error) {
	rows, err := s.db.Query(ctx, `SELECT document,card_source FROM fused_registered_agents WHERE account_id=$1 ORDER BY environment,name LIMIT 1001`, accountID)
	// Query failures cannot masquerade as an empty authorized catalogue.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]models.AgentRegistration, 0)
	for rows.Next() {
		value, err := scanAgent(rows)
		// One malformed record must not produce a misleading partial management snapshot.
		if err != nil {
			return nil, err
		}
		value.AccountID = accountID
		values = append(values, value)
	}
	// Fail explicitly rather than silently hiding registrations beyond the supported first release limit.
	if len(values) > 1000 {
		return nil, errors.New("agent catalogue exceeds the supported limit")
	}
	return values, rows.Err()
}

// Save creates immutable card revisions with optimistic concurrency and stable deployment identity.
func (s *postgresAgents) Save(ctx context.Context, value models.AgentRegistration, expected int64, actorID uuid.UUID) (models.AgentRegistration, error) {
	// Validation is repeated at persistence so alternate callers cannot bypass the management handler.
	if err := agentcard.ValidateRegistration(&value); err != nil {
		return value, err
	}
	tx, err := s.db.Begin(ctx)
	// No revision may be written outside the transaction retaining its source and audit record.
	if err != nil {
		return value, err
	}
	defer tx.Rollback(ctx)
	now := time.Now().UTC()
	// Creation and update have different identity invariants; updates never recreate a missing agent.
	if expected == 0 {
		value.ID = uuid.New()
		value.Revision = 1
		value.CreatedAt = now
	} else {
		previous, loadErr := scanAgent(tx.QueryRow(ctx, `SELECT document,card_source FROM fused_registered_agents WHERE account_id=$1 AND id=$2 FOR UPDATE`, value.AccountID, value.ID))
		// Stale review cannot overwrite either card metadata or a changed deployment binding.
		if loadErr != nil || previous.Revision != expected {
			return value, ErrAgentConflict
		}
		value.CreatedAt = previous.CreatedAt
		value.Revision = previous.Revision
		value.UpdatedAt = previous.UpdatedAt
		previous.AccountID = value.AccountID
		// Repeating identical input is safe and does not manufacture a new card revision.
		if reflect.DeepEqual(value, previous) {
			return previous, nil
		}
		value.Revision++
	}
	value.UpdatedAt = now
	raw, err := json.Marshal(value)
	// Serialization must complete before any row can become visible.
	if err != nil {
		return value, err
	}
	// Creation never steals a name from an existing registration.
	if expected == 0 {
		_, err = tx.Exec(ctx, `INSERT INTO fused_registered_agents(id,account_id,name,environment,revision,status,binding_hash,document,card_source) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, value.ID, value.AccountID, value.Name, value.Environment, value.Revision, value.Status, value.BindingHash, raw, []byte(value.Card))
	} else {
		_, err = tx.Exec(ctx, `UPDATE fused_registered_agents SET name=$3,environment=$4,revision=$5,status=$6,binding_hash=$7,document=$8,card_source=$9 WHERE id=$1 AND account_id=$2`, value.ID, value.AccountID, value.Name, value.Environment, value.Revision, value.Status, value.BindingHash, raw, []byte(value.Card))
	}
	// Uniqueness conflicts retain the existing stable registration instead of implicitly upserting it.
	if err != nil {
		var pgErr *pgconn.PgError
		// Stable-name collisions surface as review conflicts instead of overwriting an identity.
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return value, ErrAgentConflict
		}
		return value, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fused_agent_revisions(account_id,agent_id,revision,document,card_source,actor_id) VALUES($1,$2,$3,$4,$5,$6)`, value.AccountID, value.ID, value.Revision, raw, []byte(value.Card), actorID)
	// Current state and history must commit together for reliable review and rollback inspection.
	if err != nil {
		return value, err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fused_agent_activity(account_id,actor_kind,actor_id,target_id,action,outcome) VALUES($1,'management',$2,$3,'registration.save','allowed')`, value.AccountID, actorID, value.ID)
	// Registration without its change receipt is not a successful management mutation.
	if err != nil {
		return value, err
	}
	return value, tx.Commit(ctx)
}

// History returns retained source revisions without exposing credentials or runtime conversation data.
func (s *postgresAgents) History(ctx context.Context, accountID, id uuid.UUID) ([]models.AgentRegistration, error) {
	rows, err := s.db.Query(ctx, `SELECT document,card_source FROM fused_agent_revisions WHERE account_id=$1 AND agent_id=$2 ORDER BY revision DESC LIMIT 100`, accountID, id)
	// An unreadable history cannot be presented as an agent with no revisions.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]models.AgentRegistration, 0)
	for rows.Next() {
		value, err := scanAgent(rows)
		// Preserve revision integrity rather than skipping damaged source documents.
		if err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// IssueToken stores only a verifier and refuses disabled or cross-account deployments.
func (s *postgresAgents) IssueToken(ctx context.Context, accountID uuid.UUID, value models.AgentTokenMetadata, hash string) error {
	result, err := s.db.Exec(ctx, `INSERT INTO fused_agent_tokens(id,account_id,agent_id,name,token_hash,expires_at) SELECT $1,$2,id,$4,$5,$6 FROM fused_registered_agents WHERE account_id=$2 AND id=$3 AND status='active'`, value.ID, accountID, value.AgentID, value.Name, hash, value.ExpiresAt)
	// Missing active identity cannot issue an orphaned runtime credential.
	if err == nil && result.RowsAffected() != 1 {
		return ErrAgentUnavailable
	}
	return err
}

// Tokens lists revocation handles without returning reusable verifiers or credentials.
func (s *postgresAgents) Tokens(ctx context.Context, accountID, agentID uuid.UUID) ([]models.AgentTokenMetadata, error) {
	rows, err := s.db.Query(ctx, `SELECT id,agent_id,name,expires_at,revoked_at FROM fused_agent_tokens WHERE account_id=$1 AND agent_id=$2 ORDER BY expires_at DESC LIMIT 100`, accountID, agentID)
	// A failed read cannot imply that all deployment credentials were revoked.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]models.AgentTokenMetadata, 0)
	for rows.Next() {
		var value models.AgentTokenMetadata
		// Partial credential inventories cannot support reliable rotation decisions.
		if err := rows.Scan(&value.ID, &value.AgentID, &value.Name, &value.ExpiresAt, &value.RevokedAt); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// RevokeToken takes effect on the next authentication because agent tokens are never cached.
func (s *postgresAgents) RevokeToken(ctx context.Context, accountID, agentID, tokenID uuid.UUID) error {
	_, err := s.db.Exec(ctx, `UPDATE fused_agent_tokens SET revoked_at=COALESCE(revoked_at,now()) WHERE account_id=$1 AND agent_id=$2 AND id=$3`, accountID, agentID, tokenID)
	return err
}

// Authenticate binds the opaque credential to exactly one active registered deployment.
func (s *postgresAgents) Authenticate(ctx context.Context, hash string) (models.AgentCaller, error) {
	value := models.AgentCaller{Kind: "agent"}
	err := s.db.QueryRow(ctx, `SELECT a.account_id,a.id FROM fused_agent_tokens t JOIN fused_registered_agents a ON a.id=t.agent_id AND a.account_id=t.account_id WHERE t.token_hash=$1 AND t.revoked_at IS NULL AND t.expires_at>now() AND a.status='active'`, hash).Scan(&value.AccountID, &value.ID)
	return value, err
}

// SetGrant validates both endpoints in one transaction before publishing a directed access relationship.
func (s *postgresAgents) SetGrant(ctx context.Context, accountID uuid.UUID, grant models.AgentGrant, actorID uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	// The policy change and audit record share one durable commit.
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var valid bool
	err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fused_registered_agents WHERE account_id=$1 AND id=$4) AND (($2='agent' AND EXISTS(SELECT 1 FROM fused_registered_agents WHERE account_id=$1 AND id=$3)) OR ($2='app' AND EXISTS(SELECT 1 FROM fused_app_families WHERE account_id=$1 AND app_family_id=$3 AND kind IN ('sdk','mcp') AND archived_at IS NULL)))`, accountID, grant.Caller.Kind, grant.Caller.ID, grant.TargetID).Scan(&valid)
	// Caller-supplied identifiers never create cross-workspace or unknown-principal grants.
	if err != nil || !valid {
		return ErrAgentUnavailable
	}
	_, err = tx.Exec(ctx, `INSERT INTO fused_agent_grants(account_id,caller_kind,caller_id,target_id,active,actor_id) VALUES($1,$2,$3,$4,$5,$6) ON CONFLICT(account_id,caller_kind,caller_id,target_id) DO UPDATE SET active=EXCLUDED.active,revision=fused_agent_grants.revision+1,actor_id=EXCLUDED.actor_id,updated_at=now()`, accountID, grant.Caller.Kind, grant.Caller.ID, grant.TargetID, grant.Active, actorID)
	// A failed upsert cannot leave an audit event claiming approval succeeded.
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO fused_agent_activity(account_id,actor_kind,actor_id,target_id,action,outcome) VALUES($1,'management',$2,$3,'grant.change',$4)`, accountID, actorID, grant.TargetID, grantOutcome(grant.Active))
	// Grant mutations require a matching durable management receipt.
	if err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// grantOutcome gives audit readers an explicit approval or revocation outcome.
func grantOutcome(active bool) string {
	// Revocation is a successful policy action, not an execution failure.
	if active {
		return "granted"
	}
	return "revoked"
}

// Grants reads the same relationship rows for the target's callers and the agent's dependencies.
func (s *postgresAgents) Grants(ctx context.Context, accountID, id uuid.UUID) ([]models.AgentGrant, error) {
	rows, err := s.db.Query(ctx, `SELECT caller_kind,caller_id,target_id,active,revision FROM fused_agent_grants WHERE account_id=$1 AND (target_id=$2 OR (caller_kind='agent' AND caller_id=$2)) ORDER BY caller_kind,caller_id,target_id`, accountID, id)
	// Incomplete access views must not be mistaken for missing grants.
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	values := make([]models.AgentGrant, 0)
	for rows.Next() {
		var value models.AgentGrant
		// Every row contributes an exact directed relationship, never a derived transitive grant.
		if err := rows.Scan(&value.Caller.Kind, &value.Caller.ID, &value.TargetID, &value.Active, &value.Revision); err != nil {
			return nil, err
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// Allowed checks current direct access and both lifecycle endpoints on every invocation and discovery.
func (s *postgresAgents) Allowed(ctx context.Context, caller models.AgentCaller, targetID uuid.UUID) (bool, error) {
	var allowed bool
	err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM fused_agent_grants g JOIN fused_registered_agents a ON a.id=g.target_id AND a.account_id=g.account_id WHERE g.account_id=$1 AND g.caller_kind=$2 AND g.caller_id=$3 AND g.target_id=$4 AND g.active AND a.status='active' AND (($2='agent' AND EXISTS(SELECT 1 FROM fused_registered_agents c WHERE c.account_id=$1 AND c.id=$3 AND c.status='active')) OR ($2='app' AND EXISTS(SELECT 1 FROM fused_app_families f JOIN fused_apps app ON app.app_family_id=f.app_family_id WHERE f.account_id=$1 AND f.app_family_id=$3 AND f.archived_at IS NULL AND app.app_id=$5 AND app.status IN ('active','deprecated')))))`, caller.AccountID, caller.Kind, caller.ID, targetID, caller.AppID).Scan(&allowed)
	return allowed, err
}

// ResolveBindings admits only explicitly granted destinations for the existing consumer family.
func (s *postgresAgents) ResolveBindings(ctx context.Context, accountID, familyID uuid.UUID, refs map[string]models.AgentReference) ([]models.AgentBinding, error) {
	values := make([]models.AgentBinding, 0, len(refs))
	for alias, ref := range refs {
		var id uuid.UUID
		err := s.db.QueryRow(ctx, `SELECT a.id FROM fused_registered_agents a JOIN fused_agent_grants g ON g.account_id=a.account_id AND g.target_id=a.id WHERE a.account_id=$1 AND a.name=$2 AND a.environment=$3 AND a.status='active' AND g.caller_kind='app' AND g.caller_id=$4 AND g.active`, accountID, ref.Agent, ref.Environment, familyID).Scan(&id)
		// Pending or revoked requirements block publication instead of broadening app authority.
		if err != nil {
			return nil, ErrAgentUnavailable
		}
		value, err := s.Get(ctx, accountID, id)
		// Registration deletion or concurrent changes must not produce partial bindings.
		if err != nil {
			return nil, err
		}
		card, err := agentcard.Decode(value.Card)
		// Only validated metadata may be embedded in a generated consumer.
		if err != nil {
			return nil, err
		}
		values = append(values, models.AgentBinding{Alias: alias, AgentID: id, Name: value.Name, Environment: value.Environment, Revision: value.Revision, BindingHash: value.BindingHash, Description: card.Description})
	}
	// Deterministic ordering makes plan hashes independent from authored map iteration.
	sort.Slice(values /* Alias order keeps immutable app plans deterministic. */, func(i, j int) bool { return values[i].Alias < values[j].Alias })
	return values, nil
}

// ReadBindings reads authority only from a successfully applied immutable app plan.
func (s *postgresAgents) ReadBindings(ctx context.Context, accountID, appID uuid.UUID) ([]models.AgentBinding, error) {
	var raw []byte
	err := s.db.QueryRow(ctx, `SELECT COALESCE(plan.resolved_payload->'agents','[]'::jsonb) FROM fused_apps app JOIN fused_app_families f ON f.app_family_id=app.app_family_id LEFT JOIN LATERAL(SELECT resolved_payload FROM fused_config_plans p WHERE p.config_key=app.config_key AND p.source_hash=app.source_hash AND p.status='applied' AND NOT COALESCE((p.resolved_payload->>'noop')::boolean,false) ORDER BY p.applied_at DESC,p.created_at DESC LIMIT 1) plan ON true WHERE app.account_id=$1 AND app.app_id=$2 AND app.status IN ('active','deprecated') AND f.archived_at IS NULL AND f.kind IN ('sdk','mcp')`, accountID, appID).Scan(&raw)
	// A surviving app row without admitted scope cannot infer authority from the current catalogue.
	if err != nil {
		return nil, err
	}
	var values []models.AgentBinding
	err = json.Unmarshal(raw, &values)
	return values, err
}

// BindObject replaces upstream IDs with opaque caller/version/destination-bound handles.
func (s *postgresAgents) BindObject(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, kind, remote string) (string, error) {
	local := "fused_" + uuid.NewString()
	err := s.db.QueryRow(ctx, `INSERT INTO fused_agent_objects(account_id,caller_kind,caller_id,app_id,target_id,binding_hash,kind,local_id,remote_id) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9) ON CONFLICT(account_id,caller_kind,caller_id,app_id,target_id,binding_hash,kind,remote_id) DO UPDATE SET remote_id=EXCLUDED.remote_id RETURNING local_id`, caller.AccountID, caller.Kind, caller.ID, caller.AppID, target.ID, target.BindingHash, kind, local, remote).Scan(&local)
	return local, err
}

// ResolveObject prevents a leaked task/context ID from crossing any authorization boundary.
func (s *postgresAgents) ResolveObject(ctx context.Context, caller models.AgentCaller, target models.AgentRegistration, kind, local string) (string, error) {
	var remote string
	err := s.db.QueryRow(ctx, `SELECT remote_id FROM fused_agent_objects WHERE account_id=$1 AND caller_kind=$2 AND caller_id=$3 AND app_id=$4 AND target_id=$5 AND binding_hash=$6 AND kind=$7 AND local_id=$8`, caller.AccountID, caller.Kind, caller.ID, caller.AppID, target.ID, target.BindingHash, kind, local).Scan(&remote)
	return remote, err
}

// Record stores bounded decisions and outcomes without retaining message bodies or secrets.
func (s *postgresAgents) Record(ctx context.Context, caller models.AgentCaller, target uuid.UUID, action, outcome string) error {
	_, err := s.db.Exec(ctx, `INSERT INTO fused_agent_activity(account_id,actor_kind,actor_id,target_id,action,outcome) VALUES($1,$2,$3,$4,$5,$6)`, caller.AccountID, caller.Kind, caller.ID, target, action, outcome)
	return err
}
