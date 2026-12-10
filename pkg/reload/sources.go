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
	// SrcSkills is one row over BOTH skill levels (user + project): the reload
	// re-scans and reloads skills on every run, so detection has to cover them
	// too. The level belongs to the entries inside the content view, never to
	// the row.
	SrcSkills SourceID = "skills"
)

// sourceOrder is the wire row order (settings prototype truth).
var sourceOrder = []SourceID{SrcSettingsJSON, SrcClaudeGlobal, SrcClaudeProject, SrcAgentsGlobal, SrcAgentsProject, SrcMemory, SrcSystem, SrcSoul, SrcSkills}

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
	// Skills is non-nil only for the skills id: a skill has no single file to
	// show, so its content view is a delta instead of a text body. Absent for
	// every other source, which keeps the text path byte-for-byte unchanged.
	Skills *SkillsDelta `json:"skills,omitempty"`
}

// SkillChange is one skill whose stamp differs from the loaded baseline.
type SkillChange struct {
	Name  string `json:"name"`
	Scope string `json:"scope"`
}

// SkillsDelta is the skills content section: the changed entries plus counts
// for everything else, so the view stays a delta and never a listing.
type SkillsDelta struct {
	Changed   []SkillChange `json:"changed"`
	Unchanged int           `json:"unchanged"`
	Total     int           `json:"total"`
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
	s[SrcSkills] = t.skillStamps()
	return s
}

// skillsDisabledDir is the disabled-marker convention the skills layout shares
// with plugins (see plugins_settings.go): the dir is state, so neither it nor
// anything under it counts as a skill here. The loader's single-level scan does
// read a SKILL.md placed directly inside it (loader.go:279 only skips
// non-dirs), and the marker stays excluded regardless — being a marker dir is
// not being a skill.
const skillsDisabledDir = ".disabled"

// maxSkillFileSize mirrors skills.maxFrontmatterFileSize (loader.go:291): the
// loader skips an oversized SKILL.md outright, so fingerprinting one would
// flag a skill the engine never loads as pending forever.
const maxSkillFileSize = 1 << 20

// skillStamps fingerprints exactly what the loader reads: one entry per
// enabled skill dir, named by the dir (its path's base) and stamped by its
// SKILL.md mtime+size. User level first, then every project level the loader
// walks to, deduped and sorted by path so the aggregate is stable across
// scans. A dir without SKILL.md is not a skill.
func (t *SourceTracker) skillStamps() []fileStamp {
	var dirs []string
	// Guarded like the ~/.gbot files above: with no HOME the user level stays
	// unstamped instead of fingerprinting a cwd-relative "skills" dir.
	if configDir, err := config.ConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(configDir, "skills"))
	}
	dirs = append(dirs, projectSkillDirs(t.workingDir)...)
	seen := make(map[string]bool, len(dirs))
	var stamps []fileStamp
	for _, dir := range dirs {
		// Dedup by identity, not spelling: the loader dedups skills through
		// EvalSymlinks (loader.go:322), so a level reachable under two names
		// (a symlinked working dir) is one level here too.
		key := dir
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			key = resolved
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue // no skills dir at this level — fail open like the loader
		}
		for _, entry := range entries {
			if !entry.IsDir() || entry.Name() == skillsDisabledDir {
				continue
			}
			skillDir := filepath.Join(dir, entry.Name())
			fi, err := os.Stat(filepath.Join(skillDir, "SKILL.md"))
			if err != nil || fi.Size() > maxSkillFileSize {
				continue
			}
			stamps = append(stamps, fileStamp{Path: skillDir, Mtime: fi.ModTime(), Size: fi.Size()})
		}
	}
	slices.SortFunc(stamps, func(a, b fileStamp) int { return strings.Compare(a.Path, b.Path) })
	return stamps
}

// projectSkillDirs mirrors skills.Registry.collectProjectSkillDirs — the walk
// from cwd upward to home (or root) that decides which .gbot/skills dirs the
// loader reads. Mirrored rather than exported: the tracker only stats, and it
// must not reach into the registry's state to know what is on disk.
func projectSkillDirs(cwd string) []string {
	var dirs []string
	home, _ := os.UserHomeDir()
	current := cwd
	for {
		dirs = append(dirs, filepath.Join(current, ".gbot", "skills"))
		parent := filepath.Dir(current)
		if parent == current {
			break // reached root
		}
		if home != "" && parent == home {
			// Check home dir too, then stop.
			dirs = append(dirs, filepath.Join(home, ".gbot", "skills"))
			break
		}
		current = parent
	}
	return dirs
}

// skillScope is the level a fingerprinted skill dir belongs to: the user
// skills dir is the only global level, every walked dir is project.
func skillScope(skillDir string) Scope {
	if configDir, err := config.ConfigDir(); err == nil && filepath.Dir(skillDir) == filepath.Join(configDir, "skills") {
		return ScopeGlobal
	}
	return ScopeProject
}

// skillsDelta diffs the current skill stamps against the loaded baseline as a
// symmetric difference: a new dir, a moved SKILL.md stamp and a removed dir
// are all changes the engine has not applied yet. A removed skill has no stamp
// left on disk, so its name and level come from the baseline entry. Unchanged
// is the intersection, Total the union — the counts describe the whole
// baseline↔disk comparison, never only what is on disk now.
func skillsDelta(loaded, now []fileStamp) *SkillsDelta {
	baseline := make(map[string]fileStamp, len(loaded))
	for _, s := range loaded {
		baseline[s.Path] = s
	}
	onDisk := make(map[string]fileStamp, len(now))
	for _, s := range now {
		onDisk[s.Path] = s
	}
	var moved []string
	// Walk the sorted stamp slices, not the maps: map iteration order is
	// randomized, and a truncated walk (a break where there should be a
	// continue) would then hide behind luck instead of failing a test.
	for _, s := range now {
		if prev, ok := baseline[s.Path]; ok && prev.Mtime.Equal(s.Mtime) && prev.Size == s.Size {
			continue
		}
		moved = append(moved, s.Path)
	}
	total := len(onDisk)
	for _, s := range loaded {
		if _, ok := onDisk[s.Path]; ok {
			continue
		}
		moved = append(moved, s.Path)
		total++
	}
	slices.Sort(moved)
	d := &SkillsDelta{Changed: make([]SkillChange, 0, len(moved))}
	for _, path := range moved {
		d.Changed = append(d.Changed, SkillChange{Name: filepath.Base(path), Scope: string(skillScope(path))})
	}
	d.Total = total
	d.Unchanged = d.Total - len(d.Changed)
	return d
}

func (t *SourceTracker) Install(s sourcesSnap) { t.mu.Lock(); t.snap = s; t.mu.Unlock() }
func (t *SourceTracker) Rescan()               { t.Install(t.Scan()) }
func (t *SourceTracker) loaded() sourcesSnap   { t.mu.Lock(); defer t.mu.Unlock(); return t.snap }

// Status diffs now against the loaded snapshot. I/O happens outside the lock.
func (t *SourceTracker) Status() Status {
	return t.statusFrom(t.loaded(), t.Scan())
}

// statusFrom derives the rows from a snapshot pair the caller already read.
// Content needs the row state and the skills delta to describe the SAME disk
// state; scanning twice would let a write landing between the two scans pair a
// stale row with a delta of the reverted disk.
func (t *SourceTracker) statusFrom(loaded, now sourcesSnap) Status {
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
		st.Sources = append(st.Sources, Source{ID: id, Name: name, Scope: scope, State: state, Paths: sourcePaths(id, paths)})
	}
	return st
}

// sourcePaths renders a row's paths. The skills row is the exception: its
// stamps are one per skill, and a machine with 40 skills would get a 40-line
// row title, so it shows the level roots that hold the skills instead.
func sourcePaths(id SourceID, stamps []fileStamp) []string {
	if id != SrcSkills {
		return displayPaths(stamps)
	}
	out := make([]string, 0, 2)
	seen := make(map[string]bool, 2)
	for _, s := range stamps {
		root := filepath.Dir(s.Path)
		if seen[root] {
			continue
		}
		seen[root] = true
		out = append(out, displayPath(root))
	}
	return out
}

// Content answers only the enum ids — never a path — so directory traversal
// is unreachable by construction. ok=false means unknown id.
func (t *SourceTracker) Content(id string) (SourceContent, bool) {
	if !knownSource(SourceID(id)) {
		return SourceContent{}, false
	}
	loaded, now := t.loaded(), t.Scan()
	st := t.statusFrom(loaded, now)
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
	case src.ID == SrcSkills && src.State != StateMissing:
		c.Skills = skillsDelta(loaded[SrcSkills], now[SrcSkills])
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

// sourceState is the D1 table. emit=false only for a source that was never
// loaded and is not on disk now — no row for a file the engine never saw, and
// no skills row for a machine with no skills at any level. Every other
// difference from the snapshot is a stale ROW, never a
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
	default: // CLAUDE.md / AGENTS.md × global / project, and skills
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
	case SrcSkills:
		// No scope: the row spans the user and project levels, and the wire
		// vocabulary has no word for that — the level rides on the delta
		// entries instead.
		return "skills", ""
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
