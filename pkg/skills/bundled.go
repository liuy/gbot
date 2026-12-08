package skills

import (
	"embed"
	"path/filepath"
	"strings"

	"github.com/liuy/gbot/pkg/types"
)

//go:embed bundled/*/SKILL.md
//go:embed bundled/*/references/*.md
var bundledSkillFS embed.FS

// RegisterBundledSkills parses and registers all embedded bundled skills.
func (r *Registry) RegisterBundledSkills() {
	for _, cmd := range parseBundledSkills() {
		r.RegisterBundledSkill(cmd)
	}
}

// parseBundledSkills parses every embedded bundled skill without touching
// registry state, so Registry.Load can seed its rebuild from the embed FS
// alone (see Load for why stale registry state must not leak in).
func parseBundledSkills() []types.SkillCommand {
	// No error branch: the go:embed directive fails the build when the
	// bundled/ tree is missing, so ReadDir cannot fail here (on a nil
	// entries list the loop below yields nil, same outcome).
	entries, _ := bundledSkillFS.ReadDir("bundled")
	var cmds []types.SkillCommand
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		skillPath := filepath.Join("bundled", entry.Name(), "SKILL.md")
		content, err := bundledSkillFS.ReadFile(skillPath)
		if err != nil {
			continue
		}
		cmd := ParseSkill(entry.Name(), skillPath, string(content), types.SkillSourceBundled)
		if cmd == nil {
			continue
		}
		// A bundled skill may carry reference documents (references/*.md).
		// The embed FS is a bundled skill's only delivery path — SourceDir is
		// a path inside the binary, not on disk, so the agent cannot Read
		// them — therefore each file's full text rides inline at the end of
		// the SKILL.md body, in filename order, under a horizontal rule (the
		// files carry their own headings).
		if refs := readBundledReferences(entry.Name()); len(refs) > 0 {
			cmd.Content += "\n\n---\n\n" + strings.Join(refs, "\n\n---\n\n")
			cmd.ContentLength = len(cmd.Content)
		}
		cmds = append(cmds, *cmd)
	}
	return cmds
}

// readBundledReferences reads a bundled skill's references/*.md files.
// fs.ReadDir returns entries sorted by filename, so the append order is
// deterministic. A skill without a references dir yields nil.
func readBundledReferences(skill string) []string {
	dir := filepath.Join("bundled", skill, "references")
	entries, err := bundledSkillFS.ReadDir(dir)
	if err != nil {
		return nil
	}
	var refs []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		data, err := bundledSkillFS.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		refs = append(refs, string(data))
	}
	return refs
}
