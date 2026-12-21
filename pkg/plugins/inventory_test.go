package plugins

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestReplHelperNames_RealHarnesses(t *testing.T) {
	appsSrc, err := os.ReadFile("../../plugins/apps/repls/harness.js")
	if err != nil {
		t.Fatalf("read apps harness: %v", err)
	}
	wantApps := []string{"search", "guide", "run", "list", "browse", "connections"}
	if got := replHelperNames(string(appsSrc)); !reflect.DeepEqual(got, wantApps) {
		t.Errorf("apps helpers = %v, want %v", got, wantApps)
	}

	browserSrc, err := os.ReadFile("../../plugins/browser/repls/harness.js")
	if err != nil {
		t.Fatalf("read browser harness: %v", err)
	}
	wantBrowser := []string{
		"setMode", "mode", "snapshot", "goto", "find", "click", "type", "select",
		"waitText", "waitGone", "evaluate", "shot", "tabBaseline", "tabCleanup", "vshot", "vclick",
	}
	if got := replHelperNames(string(browserSrc)); !reflect.DeepEqual(got, wantBrowser) {
		t.Errorf("browser helpers = %v, want %v", got, wantBrowser)
	}
}

func TestReplHelperNames_Decoys(t *testing.T) {
	src := `globalThis.x = {
  PREFIX: "p_",
  _mode: "a",
  _priv(a) { return a },
  async list(q, limit = 5) { if (q) { setTimeout(() => { }) } },
  get mode() { return 1 },
  arrow: async () => 1,
  fn: function (a) { return a },
  multi(
    a,
    b
  ) { return a },
}
`
	want := []string{"list", "mode", "multi"}
	if got := replHelperNames(src); !reflect.DeepEqual(got, want) {
		t.Errorf("replHelperNames = %v, want %v", got, want)
	}
}

func TestReplHelperNames_EmptyOrNonJs(t *testing.T) {
	for _, src := range []string{"", "not js"} {
		got := replHelperNames(src)
		if got != nil || len(got) != 0 {
			t.Errorf("replHelperNames(%q) = %v, want nil (no matches; inventoryOne owns the non-nil wire shape)", src, got)
		}
	}
}

func TestCapitalizeDisplayName(t *testing.T) {
	cases := map[string]string{
		"apps":     "Apps",
		"browser":  "Browser",
		"terminal": "Terminal",
		"":         "",
		"ünï":      "Ünï",
		"APIs":     "APIs",
		"_x":       "_x",
		"\xff":     "\xff", // invalid UTF-8: RuneError returns the name verbatim
	}
	for in, want := range cases {
		if got := capitalizeDisplayName(in); got != want {
			t.Errorf("capitalizeDisplayName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestInventoryOf_RealPlugins(t *testing.T) {
	list, err := DiscoverPluginsFromDir(filepath.Join("..", "..", "plugins"))
	if err != nil {
		t.Fatalf("DiscoverPluginsFromDir: %v", err)
	}
	inv := InventoryOf(list)
	if len(inv) != 4 {
		t.Fatalf("len(inventory) = %d, want 4: %+v", len(inv), inv)
	}
	for i, want := range []string{"apps", "browser", "speech", "terminal"} {
		if inv[i].Name != want {
			t.Errorf("inv[%d].Name = %q, want %q", i, inv[i].Name, want)
		}
	}
	for i, want := range []string{"Apps", "Browser", "Speech", "Terminal"} {
		if inv[i].DisplayName != want {
			t.Errorf("inv[%d].DisplayName = %q, want %q", i, inv[i].DisplayName, want)
		}
	}
	for i, want := range []string{"0.3.0", "0.5.0", "0.1.0", "0.1.0"} {
		if inv[i].Version != want {
			t.Errorf("inv[%d].Version = %q, want %q", i, inv[i].Version, want)
		}
	}
	wantDesc := []string{
		"Open Connector app gateway: search, inspect and run connected SaaS actions",
		"Structured browser control: accessibility-first snapshots, ref-based interaction, session persistence, live view",
		"speech.cpp serve manager: model picker, server config and live monitor card",
		"Interactive local bash sessions in the wui (xterm.js over host.spawn)",
	}
	for i, want := range wantDesc {
		if inv[i].Description != want {
			t.Errorf("inv[%d].Description = %q, want %q", i, inv[i].Description, want)
		}
	}

	apps := inv[0]
	if want := []InventoryItem{{
		Name:        "automation",
		Description: "Operate connected SaaS apps (mail, chat, docs, ...) through the local Open Connector gateway via the apps.* harness — list usable apps, search actions, read parameter guides, execute. Use when the user wants something DONE inside an app (send, post, create, look up) rather than browsed.",
	}}; !reflect.DeepEqual(apps.Skills, want) {
		t.Errorf("apps.Skills = %+v, want %+v", apps.Skills, want)
	}
	if len(apps.Agents) != 0 {
		t.Errorf("apps.Agents = %+v, want none", apps.Agents)
	}
	if len(apps.Hooks) != 0 {
		t.Errorf("apps.Hooks = %+v, want none", apps.Hooks)
	}
	if want := []string{"search", "guide", "run", "list", "browse", "connections"}; !reflect.DeepEqual(apps.ReplHelpers, want) {
		t.Errorf("apps.ReplHelpers = %v, want %v", apps.ReplHelpers, want)
	}
	if want := []InventoryService{{ID: "oc", Binary: "open-connector", Version: "v1.11.0"}}; !reflect.DeepEqual(apps.Services, want) {
		t.Errorf("apps.Services = %+v, want %+v", apps.Services, want)
	}

	browser := inv[1]
	if len(browser.Skills) != 1 || browser.Skills[0].Name != "automation" {
		t.Errorf("browser.Skills = %+v, want one skill named automation", browser.Skills)
	}
	if want := []InventoryItem{{
		Name:        "pilot",
		Description: "Browser long-task subagent — for background/parallel browsing, or tasks exceeding ~50 tool calls that need mid-flight judgment. Follows the browser:automation skill discipline; process snapshots never flow back to the main conversation; returns conclusions and key evidence only.",
	}}; !reflect.DeepEqual(browser.Agents, want) {
		t.Errorf("browser.Agents = %+v, want %+v", browser.Agents, want)
	}
	if want := []InventoryItem{{Name: "Stop", Description: "Close the tabs a task opened on Stop, keep the base tab"}}; !reflect.DeepEqual(browser.Hooks, want) {
		t.Errorf("browser.Hooks = %+v, want %+v", browser.Hooks, want)
	}
	if want := []string{
		"setMode", "mode", "snapshot", "goto", "find", "click", "type", "select",
		"waitText", "waitGone", "evaluate", "shot", "tabBaseline", "tabCleanup", "vshot", "vclick",
	}; !reflect.DeepEqual(browser.ReplHelpers, want) {
		t.Errorf("browser.ReplHelpers = %v, want %v", browser.ReplHelpers, want)
	}
	if len(browser.Services) != 0 {
		t.Errorf("browser.Services = %+v, want none", browser.Services)
	}

	speech := inv[2]
	if len(speech.Skills) != 0 || len(speech.Agents) != 0 || len(speech.Hooks) != 0 ||
		len(speech.ReplHelpers) != 0 {
		t.Errorf("speech inventory = %+v, want every but Services empty", speech)
	}
	// The locally built speech binary is a managed service now: its one
	// argsFile service shows under its bin-dir name and manifest version.
	if want := []InventoryService{{ID: "speech", Binary: "speech", Version: "0.20.0"}}; !reflect.DeepEqual(speech.Services, want) {
		t.Errorf("speech.Services = %+v, want %+v", speech.Services, want)
	}
	terminal := inv[3]
	if len(terminal.Skills) != 0 || len(terminal.Agents) != 0 || len(terminal.Hooks) != 0 ||
		len(terminal.ReplHelpers) != 0 || len(terminal.Services) != 0 {
		t.Errorf("terminal inventory = %+v, want every section empty", terminal)
	}
}

func TestInventoryOf_FixtureSections(t *testing.T) {
	dir := t.TempDir()
	const manifest = `{"name":"plug","version":"1.0.0","skills":"./skills/","repls":"./repl/"}`

	writePluginFixture(t, dir, "hooks1", map[string]string{
		"plugin.json":      manifest,
		"hooks/hooks.json": `{"description":"file level","hooks":{"Stop":[{"matcher":"m","description":"one line","hooks":[{"type":"js","code":"x"}]}]}}`,
	})
	writePluginFixture(t, dir, "hooks2", map[string]string{
		"plugin.json":      manifest,
		"hooks/hooks.json": `{"PreToolUse":[{"hooks":[{"type":"command","command":"echo"}]}]}`,
	})
	writePluginFixture(t, dir, "hooks3", map[string]string{
		"plugin.json":      manifest,
		"hooks/hooks.json": `{"PreToolUse":[{"matcher":"Edit","hooks":[{"type":"command","command":"echo"}]}]}`,
	})
	writePluginFixture(t, dir, "skills1", map[string]string{
		"plugin.json":            manifest,
		"skills/named/SKILL.md":  "---\nname: Named\ndescription: desc\n---\nbody\n",
		"skills/noname/SKILL.md": "---\ndescription: d2\n---\nbody\n",
		"skills/nodesc/SKILL.md": "---\nname: nodesc\n---\n# Title line\n\nmore\n",
	})
	if err := os.MkdirAll(filepath.Join(dir, "skills1", "skills", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	writePluginFixture(t, dir, "agents1", map[string]string{
		"plugin.json":      manifest,
		"agents/ok.md":     "---\nname: ok\ndescription: usable\n---\nbody\n",
		"agents/nodesc.md": "---\nname: nodesc\n---\nbody\n",
	})
	writePluginFixture(t, dir, "repl1", map[string]string{
		"plugin.json":    manifest,
		"repl/a.js":      "globalThis.x = {\n  one() { return 1 },\n}\n",
		"repl/b.js":      "globalThis.y = {\n  two(a) { return a },\n}\n",
		"repl/notes.txt": "  notjs() {\n",
	})

	list, err := DiscoverPluginsFromDir(dir)
	if err != nil {
		t.Fatalf("DiscoverPluginsFromDir: %v", err)
	}
	inv := InventoryOf(list)
	byName := map[string]PluginInventory{}
	for _, p := range inv {
		byName[p.Name] = p
	}
	if len(byName) != 6 {
		t.Fatalf("inventory has %d plugins, want 6: %+v", len(byName), inv)
	}

	if want := []InventoryItem{{Name: "Stop", Description: "one line"}}; !reflect.DeepEqual(byName["hooks1"].Hooks, want) {
		t.Errorf("hooks1.Hooks = %+v, want %+v", byName["hooks1"].Hooks, want)
	}
	if want := []InventoryItem{{Name: "PreToolUse", Description: ""}}; !reflect.DeepEqual(byName["hooks2"].Hooks, want) {
		t.Errorf("hooks2.Hooks = %+v, want %+v", byName["hooks2"].Hooks, want)
	}
	if want := []InventoryItem{{Name: "PreToolUse", Description: "Edit"}}; !reflect.DeepEqual(byName["hooks3"].Hooks, want) {
		t.Errorf("hooks3.Hooks = %+v, want %+v", byName["hooks3"].Hooks, want)
	}

	skills := byName["skills1"].Skills
	if len(skills) != 3 {
		t.Fatalf("skills1.Skills = %+v, want 3 entries", skills)
	}
	got := map[string]string{}
	for _, s := range skills {
		got[s.Name] = s.Description
	}
	want := map[string]string{"Named": "desc", "noname": "d2", "nodesc": "Title line"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("skills1.Skills by name = %v, want %v", got, want)
	}

	if want := []InventoryItem{{Name: "ok", Description: "usable"}}; !reflect.DeepEqual(byName["agents1"].Agents, want) {
		t.Errorf("agents1.Agents = %+v, want %+v", byName["agents1"].Agents, want)
	}

	if want := []string{"one", "two"}; !reflect.DeepEqual(byName["repl1"].ReplHelpers, want) {
		t.Errorf("repl1.ReplHelpers = %v, want %v", byName["repl1"].ReplHelpers, want)
	}
}

func TestInventoryOf_NilManifestAndEmptyList(t *testing.T) {
	if got := InventoryOf(nil); got == nil || len(got) != 0 {
		t.Errorf("InventoryOf(nil) = %v, want empty non-nil", got)
	}

	got := InventoryOf([]*ResolvedPlugin{{Name: "x"}})
	if len(got) != 1 {
		t.Fatalf("len = %d, want 1", len(got))
	}
	one := got[0]
	if one.Name != "x" || one.DisplayName != "X" {
		t.Errorf("Name/DisplayName = %q/%q, want x/X", one.Name, one.DisplayName)
	}
	if one.Version != "" || one.Description != "" {
		t.Errorf("Version/Description = %q/%q, want empty for a nil manifest", one.Version, one.Description)
	}
	if one.Skills == nil || one.Agents == nil || one.Hooks == nil || one.ReplHelpers == nil || one.Services == nil {
		t.Errorf("inventory = %+v, want every slice non-nil", one)
	}
	if len(one.Skills)+len(one.Agents)+len(one.Hooks)+len(one.ReplHelpers)+len(one.Services) != 0 {
		t.Errorf("inventory = %+v, want every section empty", one)
	}
}

// The container shape reaches the inventory as an image ref, with the binary
// fields empty.
func TestInventoryOf_ContainerService(t *testing.T) {
	list := []*ResolvedPlugin{{Name: "cont", RootPath: filepath.Join(t.TempDir(), "cont"), Manifest: &PluginManifest{
		Name:    "cont",
		Version: "1.0.0",
		Services: map[string]*ServiceSpec{
			"oc": {Image: "ghcr.io/oomol-lab/open-connector:v1.11.0"},
		},
	}}}
	inv := InventoryOf(list)
	if len(inv) != 1 || len(inv[0].Services) != 1 {
		t.Fatalf("inv = %+v, want one plugin with one service", inv)
	}
	if got := inv[0].Services[0]; got != (InventoryService{ID: "oc", Image: "ghcr.io/oomol-lab/open-connector:v1.11.0"}) {
		t.Errorf("service = %+v, want the image ref with empty binary/version", got)
	}
}
