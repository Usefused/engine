package main

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/Usefused/engine/internal/engine/accesscontrol"
	"github.com/Usefused/engine/internal/engine/bridgehost"
	"github.com/Usefused/engine/internal/engine/store"
	"github.com/Usefused/engine/internal/shared/capability"
	"github.com/Usefused/engine/internal/shared/models"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// invokeConsumerFixture publishes an isolated Capability App with accepted Bridge bindings,
// then invokes the bound Bridge operation directly through bridgehost.Server.
func invokeConsumerFixture(ctx context.Context, pool *pgxpool.Pool, repository store.Store, host *bridgehost.Server, actor accesscontrol.Actor, pin bridgehost.Pin, input json.RawMessage) ([]byte, error) {
	_, err := publishConsumerFixture(ctx, pool, repository, actor, pin)
	// Invalid or unpublished contract pins cannot reach runtime invocation.
	if err != nil {
		return nil, err
	}
	// A nil Bridge host cannot dispatch remote operations for the fixture.
	if host == nil {
		return nil, fmt.Errorf("bridge host unavailable")
	}
	return host.Invoke(ctx, actor.AccountID.String(), pin, input)
}

// publishConsumerFixture atomically publishes accepted Bridge contracts and their canonical app capabilities.
func publishConsumerFixture(ctx context.Context, pool *pgxpool.Pool, repository store.Store, actor accesscontrol.Actor, pin bridgehost.Pin) (uuid.UUID, error) {
	bindings, err := repository.(store.BridgeBindingStore).ResolveBridgeBindings(ctx, actor.AccountID, map[string]models.BridgeReference{"fixture": {PairingID: pin.PairingID, ProfileID: pin.ProfileID, ManifestHash: pin.ManifestHash, ConnectionID: pin.ConnectionID, OperationID: pin.OperationID}})
	// Fixture control authority cannot invent operation contracts absent from accepted storage.
	if err != nil {
		return uuid.Nil, err
	}
	keys, capabilityHash, err := capability.KeysAndHashWithBridges([]byte(`[]`), bindings)
	// Fixture publication must use the same capability identity as production app apply.
	if err != nil {
		return uuid.Nil, err
	}
	payload, _ := json.Marshal(map[string]any{"bridges": bindings})
	family, id, plan := uuid.New(), uuid.New(), uuid.New()
	name := "fixture:" + id.String()
	tx, err := pool.Begin(ctx)
	// Publication must be atomic so runtime readers never observe partial app state.
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback(context.WithoutCancel(ctx))
	statements := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO fused_app_families(app_family_id,account_id,kind,canonical_name,display_name,target_language,owner_subject_id) VALUES($1,$2,'unified_app',$3,'Bridge fixture','typescript',$4)`, []any{family, actor.AccountID, name, actor.SubjectID}},
		{`INSERT INTO fused_apps(app_id,app_family_id,account_id,version,config_key,source_hash,status,selections,scope_schema_version,capability_hash) VALUES($1,$2,$3,'1.0.0',$4,'fixture','active','[]',$5,$6)`, []any{id, family, actor.AccountID, name, models.AppScopeSchemaVersion, capabilityHash}},
		{`INSERT INTO fused_app_capabilities(app_id,capability_key) SELECT $1,unnest($2::text[])`, []any{id, keys}},
		{`INSERT INTO fused_config_plans(id,config_key,config_type,source_hash,status,resolved_payload,required_permissions,owner_subject_id) VALUES($1,$2,'unified_app','fixture','applied',$3,'[]',$4)`, []any{plan, name, payload, actor.SubjectID}},
	}
	for _, statement := range statements {
		// Stop and roll back all fixture publication state on the first relational failure.
		if _, err = tx.Exec(ctx, statement.sql, statement.args...); err != nil {
			return uuid.Nil, err
		}
	}
	// Commit only after every relational fixture write succeeds.
	if err = tx.Commit(ctx); err != nil {
		return uuid.Nil, err
	}
	return id, nil
}
