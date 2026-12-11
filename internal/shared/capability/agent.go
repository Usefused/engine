package capability

import (
	"github.com/Usefused/engine/internal/shared/models"
	"sort"
)

// KeysAndHashWithAgents includes destination identity in existing family-token expansion checks.
func KeysAndHashWithAgents(raw []byte, bridges []models.BridgeBinding, agents []models.AgentBinding, attachments ...models.UnifiedAppBinding) ([]string, string, error) {
	keys, hash, err := KeysAndHashWithBridges(raw, bridges, attachments...)
	// Existing app capability hashes remain unchanged when no agent is selected.
	if err != nil || len(agents) == 0 {
		return keys, hash, err
	}
	for _, binding := range agents {
		keys = append(keys, "agent:"+binding.AgentID.String()+":"+binding.BindingHash+":operation:agent:"+binding.Alias)
	}
	sort.Strings(keys)
	return keys, hashKeys(keys), nil
}
