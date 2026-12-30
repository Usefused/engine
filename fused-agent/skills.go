// Package fusedagent serves embedded progressive skills from fused-agent/skills/*/SKILL.md.
package fusedagent

import (
	"context"
	"fmt"
	"io/fs"
	"path"
	"sort"
	"strings"

	"github.com/usefused/harnest/sdk/go/harnest"
	"gopkg.in/yaml.v3"
)

// skillFrontmatter captures the required name and description headers in each SKILL.md file.
type skillFrontmatter struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
}

// embeddedSkill stores a parsed skill descriptor alongside its full Markdown instructions.
type embeddedSkill struct {
	descriptor harnest.SkillDescriptor
	content    string
}

// embeddedSkillSource implements harnest.SkillSource backed by compile-time embedded SKILL.md files.
type embeddedSkillSource struct {
	ordered []embeddedSkill
	byID    map[string]embeddedSkill
}

// newEmbeddedSkillSource parses all embedded skills/*/SKILL.md playbooks in deterministic order.
func newEmbeddedSkillSource() (*embeddedSkillSource, error) {
	entries, err := fs.ReadDir(embeddedSkillsFS, "skills")
	// Fail initialization if the embedded skills directory cannot be enumerated.
	if err != nil {
		return nil, fmt.Errorf("read embedded skills: %w", err)
	}
	src := &embeddedSkillSource{
		byID: make(map[string]embeddedSkill, len(entries)),
	}
	for _, entry := range entries {
		// Each skill lives in its own named directory under skills/.
		if !entry.IsDir() {
			continue
		}
		skillPath := path.Join("skills", entry.Name(), "SKILL.md")
		raw, err := fs.ReadFile(embeddedSkillsFS, skillPath)
		// Missing SKILL.md indicates a broken skill bundle that must fail startup cleanly.
		if err != nil {
			return nil, fmt.Errorf("read embedded skill %q: %w", entry.Name(), err)
		}
		skill, err := parseEmbeddedSkill(entry.Name(), string(raw))
		// Invalid frontmatter must fail startup rather than silently omitting guidance.
		if err != nil {
			return nil, fmt.Errorf("parse embedded skill %q: %w", entry.Name(), err)
		}
		src.ordered = append(src.ordered, skill)
		src.byID[skill.descriptor.ID] = skill
	}
	sort.Slice(src.ordered, func(i, j int) bool {
		return src.ordered[i].descriptor.ID < src.ordered[j].descriptor.ID
	})
	return src, nil
}

// parseEmbeddedSkill validates YAML frontmatter and constructs an immutable embeddedSkill record.
func parseEmbeddedSkill(dirName, raw string) (embeddedSkill, error) {
	frontmatter, err := extractSkillFrontmatter(raw)
	// Reject skill files whose YAML frontmatter cannot be parsed.
	if err != nil {
		return embeddedSkill{}, err
	}
	id := strings.TrimSpace(frontmatter.Name)
	// Fall back to the directory name when frontmatter omits an explicit name.
	if id == "" {
		id = dirName
	}
	desc := strings.TrimSpace(frontmatter.Description)
	// Require a concise description so the model knows when to load the skill.
	if desc == "" {
		return embeddedSkill{}, fmt.Errorf("skill %q is missing a frontmatter description", id)
	}
	return embeddedSkill{
		descriptor: harnest.SkillDescriptor{
			ID:          id,
			Name:        id,
			Description: desc,
			Version:     "embedded",
		},
		content: raw,
	}, nil
}

// extractSkillFrontmatter decodes the leading --- YAML block from a SKILL.md document.
func extractSkillFrontmatter(raw string) (skillFrontmatter, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	// Skills without a leading frontmatter fence return an empty struct for validation.
	if !strings.HasPrefix(normalized, "---\n") {
		return skillFrontmatter{}, nil
	}
	rest := normalized[len("---\n"):]
	end := strings.Index(rest, "\n---\n")
	// Handle frontmatter closed at the very end of the document as well.
	if end < 0 {
		if strings.HasSuffix(rest, "\n---") {
			end = len(rest) - len("\n---")
		} else {
			return skillFrontmatter{}, fmt.Errorf("unterminated YAML frontmatter")
		}
	}
	var fm skillFrontmatter
	// Decode frontmatter strictly as YAML so malformed metadata fails loudly.
	if err := yaml.Unmarshal([]byte(rest[:end]), &fm); err != nil {
		return skillFrontmatter{}, err
	}
	return fm, nil
}

// ListSkills returns embedded skill descriptors filtered by an optional case-insensitive query.
func (s *embeddedSkillSource) ListSkills(_ context.Context, query, _ string, limit int) (harnest.SkillPage, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	items := make([]harnest.SkillDescriptor, 0, len(s.ordered))
	for _, skill := range s.ordered {
		// Filter by name or description only when the caller passed a non-empty query.
		if needle != "" &&
			!strings.Contains(strings.ToLower(skill.descriptor.ID), needle) &&
			!strings.Contains(strings.ToLower(skill.descriptor.Description), needle) {
			continue
		}
		items = append(items, skill.descriptor)
		// Respect positive page limits without truncating unbounded listings.
		if limit > 0 && len(items) >= limit {
			break
		}
	}
	return harnest.SkillPage{Items: items}, nil
}

// LoadSkill returns the full Markdown instructions for a single embedded skill by ID.
func (s *embeddedSkillSource) LoadSkill(_ context.Context, id, _ string) (harnest.SkillDocument, error) {
	key := strings.TrimSpace(id)
	skill, ok := s.byID[key]
	// Reject unknown skill names cleanly so the model can pick a valid listed skill.
	if !ok {
		return harnest.SkillDocument{}, fmt.Errorf("unknown skill %q", key)
	}
	return harnest.SkillDocument{
		Descriptor: skill.descriptor,
		Content:    skill.content,
	}, nil
}

// LoadSkillResource reports not-found because embedded Fused skills ship self-contained playbooks.
func (s *embeddedSkillSource) LoadSkillResource(_ context.Context, id, resourcePath, _ string) (harnest.SkillResource, error) {
	return harnest.SkillResource{}, fmt.Errorf("skill resource %q not found in skill %q", resourcePath, id)
}
