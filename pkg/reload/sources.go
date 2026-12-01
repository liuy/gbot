package reload

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/liuy/gbot/pkg/config"
	ctxbuild "github.com/liuy/gbot/pkg/context"
	"github.com/liuy/gbot/pkg/memory/long"
)

type SourceID string

const (
	SrcSettingsJSON  SourceID = "settings_json"
	SrcClaudeGlobal  SourceID = "claude_md_global"
	SrcClaudeProject SourceID = "claude_md_project"
	SrcAgentsGlobal  SourceID = "agents_md_global"
	SrcAgentsProject SourceID = "agents_md_project"
	SrcMemory        SourceID = "memory_md"
	SrcSystem        SourceID = "system_md"
	SrcSoul          SourceID = "soul_md"
)

// sourceOrder is the wire row order (settings prototype truth).
var sourceOrder = []SourceID{SrcSettingsJSON, SrcClaudeGlobal, SrcClaudeProject, SrcAgentsGlobal, SrcAgentsProject, SrcMemory, SrcSystem, SrcSoul}

type SourceState string

const (
	StateSynced  SourceState = "synced"
	StateStale   SourceState = "stale"
	StateBuiltin SourceState = "builtin"
	StateMissing SourceState = "missing"
)

type Scope string

const (
	ScopeGlobal  Scope = "global"
	ScopeProject Scope = "project"
	ScopeMemory  Scope = "memory"
)

// Source is one config-surface row on the wire. Go emits enums only; the
// wui owns every word of copy (NoteKey precedent).
type Source struct {
	ID    SourceID    `json:"id"`
	Name  string      `json:"name"`
	Scope Scope       `json:"scope"`
	State SourceState `json:"state"`
	Paths []string    `json:"paths"`
}

type Status struct {
	Sources []Source `json:"sources"`
	// Stale is the number of rows in state stale — every pending source is a
	// row (a vanished or blanked CLAUDE/AGENTS keeps its row with the
	// snapshot path), so the count is always visible in the list itself.
	Stale int `json:"stale"`
}

type SourceContent struct {
	ID      SourceID    `json:"id"`
	State   SourceState `json:"state"`
	Content string      `json:"content"`
}

type fileStamp struct {
	Path  string
	Mtime time.Time
	Size  int64
}

// sourcesSnap is replaced wholesale on Install and never mutated, so the
// read side may share the map without a lock after the snapshot read.
type sourcesSnap map[SourceID][]fileStamp

// SourceTracker diffs the on-disk config sources against the stamps taken
// when the process last loaded them. Lazy by design: no watcher — the wui
// asks on open/expand/after-reload.
type SourceTracker struct {
	workingDir string
	mu         sync.Mutex
	snap       sourcesSnap
}

func NewSourceTracker(workingDir string) *SourceTracker {
	t := &SourceTracker{workingDir: workingDir}
	t.Rescan()
	return t
}

// Scan stats every source now. Pure: installs nothing.
//
// Walk sources go through ctxbuild.ContextFiles and SYSTEM/SOUL through
// stampsOfNonBlank — both READ the files instead of bare-stat'ing them,
// because the engine treats a whitespace-only file as absent (LoadContextFiles
// skips it; LoadSystemFile/SoulExpansion fall back to the embedded default).
// A blank file must not show "synced" over content the engine never loads;
// the trade is a handful of small reads per lazy GET, acceptable with no
// watcher behind it.
func (t *SourceTracker) Scan() sourcesSnap {
	s := sourcesSnap{}
	s[SrcSystem] = []fileStamp{}
	s[SrcSoul] = []fileStamp{}
	// Guarded like readSettingsRaw / displaySettingsPath: with no HOME the
	// ~/.gbot sources stay unstamped (settings_json keeps its project path,
	// SYSTEM/SOUL read as builtin) instead of filepath.Join("", ...) producing
	// a path relative to the process cwd.
	userSettings := []fileStamp{}
	if configDir, err := config.ConfigDir(); err == nil {
		userSettings = stampsOf(filepath.Join(configDir, "settings.json"))
		s[SrcSystem] = stampsOfNonBlank(filepath.Join(configDir, "SYSTEM.md"))
		s[SrcSoul] = stampsOfNonBlank(filepath.Join(configDir, "SOUL.md"))
	}
	// User file first: the content view lists it ahead of the project file
	// (D1), and the order is part of sameStamps.
	s[SrcSettingsJSON] = append(userSettings, stampsOf(filepath.Join(t.workingDir, ".gbot", "settings.json"))...)
	global, project := ctxbuild.ContextFiles(t.workingDir)
	s[SrcAgentsGlobal], s[SrcClaudeGlobal] = stampsByName(global, "AGENTS.md"), stampsByName(global, "CLAUDE.md")
	s[SrcAgentsProject], s[SrcClaudeProject] = stampsByName(project, "AGENTS.md"), stampsByName(project, "CLAUDE.md")
	s[SrcMemory] = stampsOf(long.GetMemoryEntrypoint(t.workingDir))
	return s
}

func (t *SourceTracker) Install(s sourcesSnap) { t.mu.Lock(); t.snap = s; t.mu.Unlock() }
func (t *SourceTracker) Rescan()               { t.Install(t.Scan()) }
func (t *SourceTracker) loaded() sourcesSnap   { t.mu.Lock(); defer t.mu.Unlock(); return t.snap }

// Status diffs now against the loaded snapshot. I/O happens outside the lock.
func (t *SourceTracker) Status() Status {
	loaded, now := t.loaded(), t.Scan()
	st := Status{Sources: []Source{}}
	for _, id := range sourceOrder {
		state, emit := sourceState(id, loaded[id], now[id])
		// A non-emitted walk source is "never loaded, nothing on disk" — never
		// stale — so counting after the continue keeps Stale == number of
		// stale rows the client can see.
		if !emit {
			continue
		}
		if state == StateStale {
			st.Stale++
		}
		paths := now[id]
		if len(paths) == 0 {
			paths = loaded[id]
		}
		name, scope := sourceMeta(id)
		st.Sources = append(st.Sources, Source{ID: id, Name: name, Scope: scope, State: state, Paths: displayPaths(paths)})
	}
	return st
}

// Content answers only the eight enum ids — never a path — so directory
// traversal is unreachable by construction. ok=false means unknown id.
func (t *SourceTracker) Content(id string) (SourceContent, bool) {
	if !knownSource(SourceID(id)) {
		return SourceContent{}, false
	}
	st := t.Status()
	src := Source{ID: SourceID(id), State: StateMissing}
	for i := range st.Sources {
		if st.Sources[i].ID == SourceID(id) {
			src = st.Sources[i]
		}
	}
	c := SourceContent{ID: src.ID, State: src.State}
	switch {
	case src.State == StateBuiltin && src.ID == SrcSystem:
		c.Content = ctxbuild.DefaultBasePrompt()
	case src.State == StateBuiltin && src.ID == SrcSoul:
		c.Content = ctxbuild.DefaultSoulPrompt()
	case src.State != StateMissing:
		c.Content = t.readContent(src.ID)
	}
	return c, true
}

// readContent is the content-view read, one row per source family. SYSTEM/
// SOUL go through LoadSystemFile/LoadSoulFile (HOME guard + TrimSpace — the
// same functions the engine hot-reads every API call), settings/memory are
// verbatim viewers, walk sources are the engine's TrimSpace'd bytes.
func (t *SourceTracker) readContent(id SourceID) string {
	switch id {
	case SrcSettingsJSON:
		// Verbatim viewer: the user file bare (the common case — no project
		// file — must equal the file bytes exactly), the project file appended
		// as a labeled section when present.
		var b strings.Builder
		if configDir, err := config.ConfigDir(); err == nil {
			if data, err := os.ReadFile(filepath.Join(configDir, "settings.json")); err == nil {
				b.Write(data)
			}
		}
		proj := filepath.Join(t.workingDir, ".gbot", "settings.json")
		if data, err := os.ReadFile(proj); err == nil {
			if b.Len() > 0 {
				b.WriteString("\n\n")
			}
			b.WriteString("--- " + displayPath(proj) + " ---\n")
			b.Write(data)
		}
		return b.String()
	case SrcMemory:
		data, err := os.ReadFile(long.GetMemoryEntrypoint(t.workingDir))
		if err != nil {
			return ""
		}
		return string(data)
	case SrcClaudeGlobal, SrcClaudeProject, SrcAgentsGlobal, SrcAgentsProject:
		global, project := ctxbuild.ContextFiles(t.workingDir)
		var name string
		var files []ctxbuild.ContextFile
		switch id {
		case SrcClaudeGlobal:
			name, files = "CLAUDE.md", global
		case SrcClaudeProject:
			name, files = "CLAUDE.md", project
		case SrcAgentsGlobal:
			name, files = "AGENTS.md", global
		case SrcAgentsProject:
			name, files = "AGENTS.md", project
		}
		var sections []fileSection
		for _, f := range files {
			if filepath.Base(f.Path) == name {
				sections = append(sections, fileSection{Path: f.Path, Content: f.Content})
			}
		}
		return joinSections(sections)
	case SrcSystem:
		s, _ := ctxbuild.LoadSystemFile()
		return s
	case SrcSoul:
		s, _ := ctxbuild.LoadSoulFile()
		return s
	}
	return ""
}

// sourceState is the D1 table. emit=false only for a walk source that was
// never loaded and is not on disk now — no row for a file the engine never
// saw. Every other difference from the snapshot is a stale ROW, never a
// hidden count: the engine still holds the old bytes and the next reload
// replaces them, so the user must see which file is pending.
func sourceState(id SourceID, loaded, now []fileStamp) (SourceState, bool) {
	same := sameStamps(loaded, now)
	switch id {
	case SrcSystem, SrcSoul:
		// Hot-read on every API call: never stale; absent or blank = builtin.
		if len(now) == 0 {
			return StateBuiltin, true
		}
		return StateSynced, true
	case SrcSettingsJSON, SrcMemory:
		if !same {
			return StateStale, true
		}
		if len(now) == 0 {
			return StateMissing, true
		}
		return StateSynced, true
	default: // CLAUDE.md / AGENTS.md × global / project
		if !same {
			return StateStale, true
		}
		if len(now) == 0 {
			return "", false // never loaded, nothing on disk: no row
		}
		return StateSynced, true
	}
}

// stampsOfNonBlank is stampsOf for SYSTEM.md / SOUL.md: LoadSystemFile and
// SoulExpansion fall back to the embedded default when TrimSpace is empty,
// so a blank file must read as absent here too — otherwise the row would say
// "synced" over a prompt the engine never loads. The read is the price of
// that agreement (two tiny files per lazy GET).
func stampsOfNonBlank(paths ...string) []fileStamp {
	nonBlank := make([]string, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err == nil && strings.TrimSpace(string(data)) != "" {
			nonBlank = append(nonBlank, p)
		}
	}
	return stampsOf(nonBlank...)
}

func knownSource(id SourceID) bool {
	return slices.Contains(sourceOrder, id)
}

func sourceMeta(id SourceID) (string, Scope) {
	switch id {
	case SrcSettingsJSON:
		return "settings.json", ScopeGlobal
	case SrcClaudeGlobal:
		return "CLAUDE.md", ScopeGlobal
	case SrcClaudeProject:
		return "CLAUDE.md", ScopeProject
	case SrcAgentsGlobal:
		return "AGENTS.md", ScopeGlobal
	case SrcAgentsProject:
		return "AGENTS.md", ScopeProject
	case SrcMemory:
		return "MEMORY.md", ScopeMemory
	case SrcSystem:
		return "SYSTEM.md", ScopeGlobal
	case SrcSoul:
		return "SOUL.md", ScopeGlobal
	}
	return "", ""
}

func sameStamps(a, b []fileStamp) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Path != b[i].Path || !a[i].Mtime.Equal(b[i].Mtime) || a[i].Size != b[i].Size {
			return false
		}
	}
	return true
}

func stampsOf(paths ...string) []fileStamp {
	stamps := make([]fileStamp, 0, len(paths))
	for _, p := range paths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		stamps = append(stamps, fileStamp{Path: p, Mtime: fi.ModTime(), Size: fi.Size()})
	}
	return stamps
}

func stampsByName(files []ctxbuild.ContextFile, name string) []fileStamp {
	var stamps []fileStamp
	for _, f := range files {
		if filepath.Base(f.Path) != name {
			continue
		}
		stamps = append(stamps, stampsOf(f.Path)...)
	}
	if stamps == nil {
		return []fileStamp{}
	}
	return stamps
}

func displayPaths(stamps []fileStamp) []string {
	out := make([]string, 0, len(stamps))
	for _, s := range stamps {
		out = append(out, displayPath(s.Path))
	}
	return out
}

type fileSection struct {
	Path    string
	Content string
}

// joinSections renders the walk-source content: one file verbatim (its
// ContextFile.Content bytes), several files as `--- <displayPath> ---`
// headed sections separated by a blank line, cwd section first.
func joinSections(sections []fileSection) string {
	if len(sections) == 0 {
		return ""
	}
	if len(sections) == 1 {
		return sections[0].Content
	}
	var b strings.Builder
	for i, s := range sections {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("--- " + displayPath(s.Path) + " ---\n")
		b.WriteString(s.Content)
	}
	return b.String()
}
