package plugins

import (
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// InventoryItem is one named entry (skill, agent, hook event) with the
// one-line description the settings plugin list shows under the name.
type InventoryItem struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

// InventoryService is one managed-service declaration: a binary (with its
// version) or an image.
type InventoryService struct {
	ID      string `json:"id"`
	Binary  string `json:"binary"`
	Version string `json:"version"`
	Image   string `json:"image"`
}

// PluginInventory is the display-only "what the plugin gives the model" list
// for the wui settings page. Every slice is non-nil so the wire shape is
// always `[]`, never null. Disabled plugins are included (Enabled=false) so
// the settings page can list them with their switch off — the pieces loaders
// gate on the same marker, this path deliberately does not.
type PluginInventory struct {
	Name        string             `json:"name"`        // directory name
	DisplayName string             `json:"displayName"` // directory name, first rune upper-cased
	Version     string             `json:"version"`
	Description string             `json:"description"` // plugin.json description verbatim
	Enabled     bool               `json:"enabled"`     // false iff the .disabled marker exists
	Skills      []InventoryItem    `json:"skills"`
	Agents      []InventoryItem    `json:"agents"`
	Hooks       []InventoryItem    `json:"hooks"`
	ReplHelpers []string           `json:"replHelpers"`
	Services    []InventoryService `json:"services"`
}

// InventoryOf builds the inventory for an already-discovered plugin list (the
// wui reuses its discovery seam and re-scans per request). It re-reads the
// on-disk pieces through the same tolerant loaders the engine uses, so a
// broken piece is warned-and-skipped rather than failing the whole list.
func InventoryOf(list []*ResolvedPlugin) []PluginInventory {
	out := make([]PluginInventory, 0, len(list))
	for _, p := range list {
		out = append(out, inventoryOne(p))
	}
	return out
}

func inventoryOne(p *ResolvedPlugin) PluginInventory {
	inv := PluginInventory{
		Name: p.Name, DisplayName: capitalizeDisplayName(p.Name),
		Enabled:     !IsDisabled(filepath.Dir(p.RootPath), p.Name),
		Skills:      []InventoryItem{},
		Agents:      []InventoryItem{},
		Hooks:       []InventoryItem{},
		ReplHelpers: []string{},
		Services:    []InventoryService{},
	}
	if p.Manifest == nil {
		return inv
	}
	inv.Version, inv.Description = p.Manifest.Version, p.Manifest.Description
	for _, s := range loadSkills(p) {
		name := s.DisplayName
		if name == "" {
			name = strings.TrimPrefix(s.Name, p.Name+":")
		}
		inv.Skills = append(inv.Skills, InventoryItem{Name: name, Description: s.Description})
	}
	for _, a := range loadAgents(p) {
		inv.Agents = append(inv.Agents, InventoryItem{Name: strings.TrimPrefix(a.AgentType, p.Name+":"), Description: a.WhenToUse})
	}
	hc := loadHooks(p)
	for _, event := range slices.Sorted(maps.Keys(hc)) {
		for _, m := range hc[event] {
			desc := m.Description
			if desc == "" {
				desc = m.Matcher
			}
			inv.Hooks = append(inv.Hooks, InventoryItem{Name: event, Description: desc})
		}
	}
	for _, rs := range loadReplScripts(p) {
		inv.ReplHelpers = append(inv.ReplHelpers, replHelperNames(rs.Source)...)
	}
	for _, id := range slices.Sorted(maps.Keys(p.Manifest.Services)) {
		spec := p.Manifest.Services[id]
		svc := InventoryService{ID: id}
		if spec.Binary != nil {
			svc.Binary, svc.Version = spec.Binary.Name, spec.Binary.Version
		} else {
			svc.Image = spec.Image
		}
		inv.Services = append(inv.Services, svc)
	}
	return inv
}

// replMethodRe matches a public method-shorthand member of a top-level object
// literal: exactly two-space indent, optional async/get/set, an identifier, a
// single-line parameter list, then `{`. Known limits (pinned by tests, kept
// because the shipped harnesses are prettier-formatted): arrow and
// function-expression properties are not listed; a parameter default containing
// `)` is missed. Nested body lines sit at >=4 spaces so their `if (`, `for (`
// and `setTimeout(` lines never match; non-function properties lack the
// `(…) {` tail.
var replMethodRe = regexp.MustCompile(`(?m)^  (?:async\s+|get\s+|set\s+)?([A-Za-z_$][A-Za-z0-9_$]*)\s*\([^)]*\)\s*\{`)

// replHelperNames lists the public helper names of a REPL harness source in
// source order; `_`-prefixed privates are skipped.
func replHelperNames(src string) []string {
	var out []string
	for _, m := range replMethodRe.FindAllStringSubmatch(src, -1) {
		if name := m[1]; !strings.HasPrefix(name, "_") {
			out = append(out, name)
		}
	}
	return out
}

// capitalizeDisplayName upper-cases the first rune only, so an all-caps name
// such as "APIs" is returned unchanged.
func capitalizeDisplayName(name string) string {
	r, size := utf8.DecodeRuneInString(name)
	if r == utf8.RuneError {
		return name
	}
	return string(unicode.ToUpper(r)) + name[size:]
}
