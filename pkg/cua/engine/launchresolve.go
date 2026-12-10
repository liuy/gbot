package engine

import (
	"sort"
	"strings"
	"unicode"
)

// start_app's real-pid resolution tiers (user-approved extension over
// launch_app.rs, which returns the spawned pid with only the AFH swap and
// the #1615 stub-descendant fallback). On Win11 the launched exe is often a
// stub that hands off — System32\notepad.exe (~7 KB) activates the packaged
// Notepad — and packaged Notepad is single-instance, so a re-activation
// hands the window to the already-running instance. The tiers resolve the
// pid that actually owns the visible window:
//
//	Tier 1  the launched pid itself acquires a window (tools_launch.go).
//	Tier 2  pre-launch owner-pid snapshot diff: a post-launch visible
//	        window whose owner pid is new and whose identity matches.
//	Tier 3  single-instance handoff: an existing visible window whose
//	        owner matches (the measured chain: launch pid 3640 → window
//	        owned by 2860; re-activation pid 13020 → window still owned
//	        by 10912).
//
// The identity match is deliberately loose (case-insensitive substring of
// the owning process name or the window title) but deterministic: the
// needles come from LaunchIdentityNeedles, candidates scan in z-order, and
// the first match wins.

// genericIdentityWords are family words that match far too much to be useful
// needles — launching packaged Notepad must not hand off to a "Microsoft
// Store" or "Windows Security" window. They never reach the needle set.
var genericIdentityWords = map[string]bool{
	"microsoft": true,
	"windows":   true,
	"app":       true,
}

// LaunchIdentityNeedles derives the lowercase needles a candidate window
// must show: its owning process name or its title contains one, without
// regard to case.
//
//   - A packaged launch (an AUMID, or an aumid-shaped resolved target
//     `{family}!{app}` — the `shell:AppsFolder\{family}!{app}` round-trip
//     form included): the package family minus its publisher-hash tail (the
//     last `_`-segment — MSIX family names are `Name_PublisherHash`), split
//     on `.` and camel-case boundaries into words,
//     `Microsoft.WindowsNotepad_8wekyb3d8bbwe!App` → `notepad`,
//     `Microsoft.MicrosoftEdge_8wekyb3d8bbwe!App` → `edge`.
//   - Anything else: the resolved target's basename minus `.exe`
//     (`C:\Windows\System32\notepad.exe` and the bare name "notepad" both
//     → `notepad`).
//
// Needles shorter than three runes are dropped (a 1-2 char substring
// matches too much), so an over-short target yields no needles at all and
// the tiers stay disabled — the flow fails honestly instead of guessing.
func LaunchIdentityNeedles(resolvedTarget, aumid string) []string {
	if family, ok := launchFamily(resolvedTarget, aumid); ok {
		return familyNeedles(family)
	}
	base := basenameNeedle(resolvedTarget)
	if base == "" {
		return nil
	}
	return []string{base}
}

// launchFamily extracts the package family for an aumid-shaped target:
// an explicit aumid wins, else the resolved target's `{family}!{app}` tail
// after any path prefix (`shell:AppsFolder\Fam_Hash!App` → `Fam_Hash`).
func launchFamily(resolvedTarget, aumid string) (string, bool) {
	family := aumid
	if family == "" {
		tail := resolvedTarget
		if i := strings.LastIndexAny(tail, `\/`); i >= 0 {
			tail = tail[i+1:]
		}
		before, _, found := strings.Cut(tail, "!")
		if !found || before == "" {
			return "", false
		}
		family = before
	}
	family = strings.TrimPrefix(strings.TrimSpace(family), "{")
	family = strings.TrimSuffix(strings.TrimSpace(family), "}")
	return family, family != ""
}

// familyNeedles turns a package family into lowercase match words. The
// camel-case split runs on the original case — lowercasing first would fuse
// `WindowsNotepad` into one word and lose the app-specific needle.
func familyNeedles(family string) []string {
	name := family
	// The publisher hash is the family's last `_`-segment.
	if i := strings.LastIndexByte(name, '_'); i >= 0 {
		name = name[:i]
	}
	var words []string
	for _, seg := range strings.Split(name, ".") {
		for _, w := range camelWords(seg) {
			words = append(words, strings.ToLower(w))
		}
	}
	var kept []string
	for _, w := range words {
		if len([]rune(w)) < 3 || genericIdentityWords[w] {
			continue
		}
		kept = append(kept, w)
	}
	sort.Strings(kept)
	return kept
}

// basenameNeedle is the non-packaged needle: the resolved target's exe
// basename minus its extension, lowercased.
func basenameNeedle(resolvedTarget string) string {
	file, _ := SplitLaunchableTarget(resolvedTarget)
	if file == "" {
		file = resolvedTarget
	}
	lower := strings.ToLower(file)
	if i := strings.LastIndexAny(lower, `\/`); i >= 0 {
		lower = lower[i+1:]
	}
	lower = strings.TrimSuffix(lower, ".exe")
	lower = strings.Trim(strings.TrimSpace(lower), `"`)
	if len([]rune(lower)) < 3 {
		return ""
	}
	return lower
}

// camelWords splits a segment on camel-case boundaries: families are
// mixed-case (`WindowsNotepad` → `Windows`, `Notepad`), and the app-specific
// word is usually the last one.
func camelWords(s string) []string {
	runes := []rune(s)
	var words []string
	var cur strings.Builder
	for i, r := range runes {
		if unicode.IsUpper(r) && cur.Len() > 0 {
			prev := runes[i-1]
			nextLower := i+1 < len(runes) && unicode.IsLower(runes[i+1])
			if !unicode.IsUpper(prev) || nextLower {
				words = append(words, cur.String())
				cur.Reset()
			}
		}
		cur.WriteRune(r)
	}
	if cur.Len() > 0 {
		words = append(words, cur.String())
	}
	return words
}

// windowIdentityMatch reports whether the window's title or its owning
// process's name contains one of the needles.
func windowIdentityMatch(w Window, procName string, needles []string) bool {
	if len(needles) == 0 {
		return false
	}
	title := strings.ToLower(w.Title)
	exe := strings.ToLower(procName)
	for _, n := range needles {
		if strings.Contains(title, n) || strings.Contains(exe, n) {
			return true
		}
	}
	return false
}

// preLaunchWindowSnapshot is the pre-launch snapshot (launch_app.rs
// pre_launch_pids, taken over visible windows rather than all process pids
// so the diffs are window-level ones): owners feeds tier 2's new-pid diff,
// hwnds feeds tier 3's handoff diff — a same-identity window only counts as
// the single-instance handoff when its HWND postdates the launch. One
// enumeration keeps the two views consistent. An enumeration error degrades
// to empty sets — tier 2 then treats every window as new and tier 3's
// owner gate matches nothing; resolution stays best-effort around a sick
// shell.
func preLaunchWindowSnapshot(b Backend) (owners map[uint32]bool, hwnds map[uint64]bool) {
	rows, err := b.ListWindows(nil)
	owners = make(map[uint32]bool, len(rows))
	hwnds = make(map[uint64]bool, len(rows))
	if err != nil {
		return owners, hwnds
	}
	for _, w := range rows {
		owners[w.PID] = true
		hwnds[w.Hwnd] = true
	}
	return owners, hwnds
}

// newWindowMatch is tier 2: the first (z-order) visible window whose owner
// pid was absent pre-launch and whose identity matches the launch target.
func newWindowMatch(rows []Window, names map[uint32]string, pre map[uint32]bool, needles []string) (Window, bool) {
	if len(needles) == 0 {
		return Window{}, false
	}
	for _, w := range rows {
		if pre[w.PID] {
			continue
		}
		if windowIdentityMatch(w, names[w.PID], needles) {
			return w, true
		}
	}
	return Window{}, false
}

// existingWindowMatch is tier 3: the single-instance handoff, matching its
// definition exactly — a window CREATED BY THIS LAUNCH (an HWND absent from
// the pre-launch snapshot) owned by a PRE-EXISTING same-identity process.
// The HWND delta is what separates a real handoff (Win11 Notepad's new
// window under the old pid) from an unrelated pre-existing console that
// merely shares the app identity. The launched pid itself is excluded: it
// had tier 1's chance.
func existingWindowMatch(rows []Window, names map[uint32]string, preOwners map[uint32]bool, preHwnds map[uint64]bool, needles []string, launchedPID uint32) (Window, bool) {
	if len(needles) == 0 {
		return Window{}, false
	}
	for _, w := range rows {
		if !preOwners[w.PID] || w.PID == launchedPID {
			continue
		}
		if preHwnds[w.Hwnd] {
			continue
		}
		if windowIdentityMatch(w, names[w.PID], needles) {
			return w, true
		}
	}
	return Window{}, false
}
