// Package fusedagent embeds Fused's workspace assistant using the pure-Go Harnest runtime.
package fusedagent

import "embed"

// instructionsMarkdown embeds the canonical system instructions shipped with the Fused workspace agent.
//
//go:embed instructions.md
var instructionsMarkdown string

// embeddedSkillsFS embeds progressive skill playbooks loaded on demand through load_skill.
//
//go:embed skills
var embeddedSkillsFS embed.FS
