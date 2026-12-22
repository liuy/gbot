// Package config reads gbot configuration from files and environment variables.
//
// Source reference: bootstrap.ts, utils/config.ts
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lithammer/fuzzysearch/fuzzy"
	"github.com/liuy/gbot/pkg/llm"
	"github.com/liuy/gbot/pkg/types"
)

// Config holds the full application configuration.
type Config struct {
	Model     ModelSpec  `json:"model"`               // string "provider/model" or map of tiers {default,lite,pro,max,...}
	Providers []Provider `json:"providers,omitempty"` // ordered by priority, providers[0] is primary

	Desktops []RemoteDevice `json:"desktops,omitempty"` // wui remote-desktop console targets

	PermissionMode types.PermissionMode `json:"permission_mode,omitempty"`
	Permissions    json.RawMessage      `json:"permissions,omitempty"` // parsed by pkg/permission.LoadConfig()

	Theme string `json:"theme,omitempty"`

	Debug bool `json:"debug,omitempty"`

	APITimeoutMS int `json:"api_timeout_ms,omitempty"` // milliseconds

	// Web search provider API keys. Key = provider name, value = API key.
	// Empty value = anonymous mode. Omitted provider = not registered.
	// WebProxyKey is a reserved key, not a provider name — it must never be
	// registered as one. It holds the HTTP/SOCKS proxy URL (e.g.
	// "http://localhost:10809") backing ProxyHTTPClient, whose client serves
	// two consumers: the web tool (search + scraper) and the WeChat login
	// connector.
	Web map[string]string `json:"web,omitempty"`

	// PprofAddr is the TCP address for the pprof HTTP server. Empty = use
	// default "localhost:6060". Set GBOT_PPROF_ADDR env to override at
	// runtime; "off" disables the server entirely.
	PprofAddr string `json:"pprof_addr,omitempty"`

	Hooks json.RawMessage `json:"hooks,omitempty"`

	// SessionNotes controls the background session memory agent that
	// extracts SESSION_NOTES.md. Disabled defaults to false (enabled).
	// Model is optional: "provider/model" or "model" (fuzzy search);
	// empty = inherit parent engine's model.
	SessionNotes SessionNotesConfig `json:"session_notes"`

	// Dream controls the persistent background dream engine that
	// consolidates conversation memory. Disabled defaults to false (enabled)
	// using inverted Disabled semantics matching SessionNotes.
	Dream DreamConfig `json:"dream"`

	// STT holds the speech-to-text default ("provider/model"). Resolved by
	// ResolveSTT; only audio-type providers are eligible.
	STT STTConfig `json:"stt"`

	// TTS holds the text-to-speech default ("provider/model"). Resolved by
	// ResolveTTS; only audio-type providers are eligible. No voice field —
	// the server's default_voice_preset applies (10-28 ruling).
	TTS TTSConfig `json:"tts"`
}

// STTConfig configures the default speech-to-text model. The resolved audio
// provider is always served by the rolling-batch engine; leftover "engine"
// keys in older settings files are ignored by json unmarshal.
type STTConfig struct {
	Default string `json:"default,omitempty"` // "provider/model" or "model"
}

// TTSConfig configures the default text-to-speech model and voice. Voice is
// a backend-specific speaker name (e.g. audio.cpp's "Serena"); empty means
// the engine's own default preset applies.
type TTSConfig struct {
	Default string `json:"default,omitempty"` // "provider/model" or "model"
	Voice   string `json:"voice,omitempty"`
}

// SessionNotesConfig configures the session memory sub-agent.
type SessionNotesConfig struct {
	Disabled bool   `json:"disabled,omitempty"`
	Model    string `json:"model,omitempty"`
}

// DreamConfig configures the persistent dream engine. Uses Disabled (inverted
// semantics) so omitting the key from settings.json leaves dream enabled.
type DreamConfig struct {
	Disabled      bool   `json:"disabled,omitempty"`
	IdleThreshold string `json:"idle_threshold,omitempty"` // duration string: "2h", "30m"
	Cooldown      string `json:"cooldown,omitempty"`       // duration string: "6h"
	Model         string `json:"model,omitempty"`          // "provider/model" or "model"
}

// Defaults resolves the dream configuration into concrete values. Empty
// IdleThreshold defaults to 1h, empty Cooldown defaults to 12h. Returns the
// enabled flag, parsed durations, and a parse error for invalid strings.
func (d DreamConfig) Defaults() (enabled bool, idle, cooldown time.Duration, err error) {
	enabled = !d.Disabled
	idleStr := d.IdleThreshold
	if idleStr == "" {
		idleStr = "1h"
	}
	cooldownStr := d.Cooldown
	if cooldownStr == "" {
		cooldownStr = "12h"
	}
	idle, err = time.ParseDuration(idleStr)
	if err != nil {
		return enabled, 0, 0, fmt.Errorf("dream idle_threshold %q: %w", idleStr, err)
	}
	cooldown, err = time.ParseDuration(cooldownStr)
	if err != nil {
		return enabled, 0, 0, fmt.Errorf("dream cooldown %q: %w", cooldownStr, err)
	}
	return enabled, idle, cooldown, nil
}

// ModelConfig holds per-model metadata.
type ModelConfig struct {
	Context   IntOrHuman       `json:"context,omitempty"`    // context window in tokens, e.g. "200k", "1M". Default: 200k.
	Input     []string         `json:"input,omitempty"`      // accepted input types, e.g. ["text", "image"]. Default: ["text"].
	MaxTokens IntOrHuman       `json:"max_tokens,omitempty"` // max output tokens. Default: 32k.
	Thinking  llm.ThinkingMode `json:"thinking,omitempty"`   // Thinking effort axis: none|auto|low|medium|high|max (default auto). Legacy: disabled→none, enabled/adaptive→auto.
}

// Provider holds configuration for a single LLM provider.
type Provider struct {
	Name        string         `json:"name"`                   // display name, e.g. "zhipu", "minimax"
	URL         string         `json:"url"`                    // e.g. "https://api.anthropic.com"
	Keys        []string       `json:"keys"`                   // API keys or "$ENV_VAR" references
	Models      Models         `json:"models"`                 // model name → metadata. Ordered (see Models type).
	Type        string         `json:"type,omitempty"`         // "auto" (default) | "openai" | "anthropic"
	FreeFetched []string       `json:"free_fetched,omitempty"` // ids the last free fetch managed — non-empty means startup auto-refreshes; absent means hand-managed
	ExtraParams map[string]any `json:"extra_params,omitempty"` // Provider-specific params merged into request body
}

const (
	ProviderTypeAuto      = "auto"
	ProviderTypeOpenAI    = "openai"
	ProviderTypeAnthropic = "anthropic"
	ProviderTypeResponses = "responses"
	ProviderTypeAudio     = "audio"
)

// RemoteDevice is one VNC target for the wui remote-desktop console. Addr is
// normalized server-side (see wui.normalizeVNCAddr) — ws/wss dialed directly,
// http(s)/bare host forms mapped onto a ws endpoint.
type RemoteDevice struct {
	Name string `json:"name"`
	Addr string `json:"addr"`
	Pass string `json:"pass,omitempty"` // VNC password; empty = none offered
}

// ProviderType returns the resolved provider type.
func (p *Provider) ProviderType() string {
	switch p.Type {
	case ProviderTypeOpenAI, ProviderTypeAnthropic, ProviderTypeResponses, ProviderTypeAudio:
		return p.Type
	default:
		if u, err := url.Parse(p.URL); err == nil {
			if strings.HasSuffix(u.Hostname(), "anthropic.com") || strings.Contains(u.Path, "anthropic") {
				return ProviderTypeAnthropic
			}
		}
		return ProviderTypeOpenAI
	}
}

// ResolveKey resolves the first key that yields a non-empty value.
func (p *Provider) ResolveKey() string {
	for _, ref := range p.Keys {
		if after, ok := strings.CutPrefix(ref, "$"); ok {
			if v := os.Getenv(after); v != "" {
				return v
			}
		} else if ref != "" {
			return ref
		}
	}
	return ""
}

// ModelNames returns all model names defined for this provider, in
// configuration order (settings.json key order, or API-returned order
// for free providers).
func (p *Provider) ModelNames() []string {
	return p.Models.Ordered()
}

// HasModel returns true if this provider has a model with the exact name.
func (p *Provider) HasModel(name string) bool {
	return p.Models.Has(name)
}

// GetModelConfig returns the ModelConfig for a model, or nil if not found.
func (p *Provider) GetModelConfig(name string) *ModelConfig {
	if mc, ok := p.Models.Get(name); ok {
		return &mc
	}
	return nil
}

// FirstModelName returns the first model name (in config order). Used as
// fallback when Config.Model is empty.
func (p *Provider) FirstModelName() string {
	names := p.Models.Ordered()
	if len(names) == 0 {
		return ""
	}
	return names[0]
}

// DefaultConfig returns the default configuration.
func DefaultConfig() *Config {
	return &Config{
		PermissionMode: types.PermissionModeDefault,
		APITimeoutMS:   300000,
	}
}

// WebProxyKey is the reserved Web map key holding the HTTP/SOCKS proxy URL.
// It is not a search provider name, so the web tool must never register it
// as one.
const WebProxyKey = "proxy"

// ProxyHTTPClient returns an *http.Client configured with the web.proxy
// reserved key. Returns http.DefaultClient if no proxy is set.
func (c *Config) ProxyHTTPClient() *http.Client {
	proxy := c.Web[WebProxyKey]
	if proxy == "" {
		return http.DefaultClient
	}
	proxyURL, err := url.Parse(proxy)
	if err != nil {
		return http.DefaultClient
	}
	return &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(proxyURL),
		},
	}
}

// Load reads configuration from environment variables and config files.
func Load() (*Config, error) {
	cfg := DefaultConfig()

	homeDir, err := os.UserHomeDir()
	if err == nil {
		userCfgPath := filepath.Join(homeDir, ".gbot", "settings.json")
		if err := loadFromFile(cfg, userCfgPath); err != nil {
			return nil, fmt.Errorf("user config: %w", err)
		}
	}

	if err := loadFromFile(cfg, ".gbot/settings.json"); err != nil {
		return nil, fmt.Errorf("project config: %w", err)
	}

	if v := os.Getenv("API_TIMEOUT_MS"); v != "" {
		var ms int
		if _, err := fmt.Sscanf(v, "%d", &ms); err == nil && ms > 0 {
			cfg.APITimeoutMS = ms
		}
	}

	return cfg, nil
}

func loadFromFile(cfg *Config, path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return err
	}
	// Files written before the rename to "desktops" still carry the old
	// remote_desktop key; without this fallback those console targets would
	// be silently dropped on load. When both keys exist, desktops wins.
	if cfg.Desktops == nil {
		var legacy struct {
			RemoteDesktop []RemoteDevice `json:"remote_desktop"`
		}
		if err := json.Unmarshal(data, &legacy); err != nil {
			return err
		}
		cfg.Desktops = legacy.RemoteDesktop
	}
	return nil
}

// ConfigDir returns the gbot config directory (~/.gbot).
func ConfigDir() (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(homeDir, ".gbot"), nil
}

// ParseModel parses the Model field into provider name and model name.
// Formats:
//   - "provider/model" → ("provider", "model")
//   - "model"          → ("", "model") — cross-provider lookup needed
//   - ""               → ("", "") — use first provider's first model
func (c *Config) ParseModel() (providerName, modelName string, err error) {
	m := c.Model.String()
	if m == "" {
		return "", "", nil
	}
	if before, after, ok := strings.Cut(m, "/"); ok {
		return before, after, nil
	}
	return "", m, nil
}

// ResolveModel resolves Config.Model into a concrete Provider and model name.
// Handles fuzzy matching via normalizeModelName + longest prefix.
func (c *Config) ResolveModel() (*Provider, string, error) {
	providerName, modelName, err := c.ParseModel()
	if err != nil {
		return nil, "", err
	}
	return c.resolveProviderModel(providerName, modelName)
}

// ResolveModelByName resolves an arbitrary "provider/model" or "model" string
// into a Provider + model name, reusing the same fuzzy search logic as
// ResolveModel. Empty name returns nil provider (caller inherits parent).
func (c *Config) ResolveModelByName(name string) (*Provider, string, error) {
	if name == "" {
		return nil, "", nil
	}
	var providerName, modelName string
	if before, after, ok := strings.Cut(name, "/"); ok {
		providerName, modelName = before, after
	} else {
		modelName = name
	}
	return c.resolveProviderModel(providerName, modelName)
}

// resolveProviderModel is the shared resolution core for ResolveModel and
// ResolveModelByName. Audio providers are excluded everywhere — they serve
// STT via ResolveSTT, never chat.
func (c *Config) resolveProviderModel(providerName, modelName string) (*Provider, string, error) {
	// Empty model → first provider's first model.
	if modelName == "" {
		if len(c.Providers) == 0 {
			return nil, "", fmt.Errorf("no providers configured")
		}
		var p *Provider
		for i := range c.Providers {
			if c.Providers[i].ProviderType() == ProviderTypeAudio {
				continue
			}
			p = &c.Providers[i]
			break
		}
		if p == nil {
			return nil, "", fmt.Errorf("no providers configured")
		}
		first := p.FirstModelName()
		if first == "" {
			return nil, "", fmt.Errorf("provider %q has no models", p.Name)
		}
		return p, first, nil
	}

	// Provider specified → search within that provider only.
	if providerName != "" {
		p := c.findProvider(providerName)
		if p == nil {
			return nil, "", fmt.Errorf("provider %q not found", providerName)
		}
		if p.ProviderType() == ProviderTypeAudio {
			return nil, "", fmt.Errorf("provider %q is an audio provider, not usable for chat", providerName)
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched == "" {
			return nil, "", fmt.Errorf("model %q not found in provider %q", modelName, p.Name)
		}
		return p, matched, nil
	}

	// No provider → cross-provider fuzzy search.
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.ProviderType() == ProviderTypeAudio {
			continue
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched != "" {
			return p, matched, nil
		}
	}
	return nil, "", fmt.Errorf("model %q not found in any provider", modelName)
}

// ErrNotAudioProvider is returned by ResolveSTT when the resolved provider or
// model belongs to a non-audio (chat) provider. The HTTP handler maps it to a
// 400.
var ErrNotAudioProvider = errors.New("stt default must resolve to an audio provider")

// ResolveSTT resolves Config.STT.Default into an audio provider and model
// name. Empty Default is an error (mic button stays hidden).
func (c *Config) ResolveSTT() (*Provider, string, error) {
	d := c.STT.Default
	if d == "" {
		return nil, "", fmt.Errorf("stt: no default configured")
	}
	var providerName, modelName string
	if before, after, ok := strings.Cut(d, "/"); ok {
		providerName, modelName = before, after
	} else {
		modelName = d
	}
	if providerName != "" {
		p := c.findProvider(providerName)
		if p == nil {
			return nil, "", fmt.Errorf("stt: provider %q not found", providerName)
		}
		if p.ProviderType() != ProviderTypeAudio {
			return nil, "", ErrNotAudioProvider
		}
		// "auto" delegates the model choice to the serving backend (speech.cpp
		// answers with whatever it has mounted), so no catalog match is done
		// and the model name resolves empty — the rolling client omits the
		// form field entirely in that case.
		if modelName == "auto" {
			return p, "", nil
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched == "" {
			return nil, "", fmt.Errorf("stt: model %q not found in provider %q", modelName, p.Name)
		}
		return p, matched, nil
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.ProviderType() != ProviderTypeAudio {
			continue
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched != "" {
			return p, matched, nil
		}
	}
	return nil, "", ErrNotAudioProvider
}

// ResolveTTS resolves Config.TTS.Default into an audio provider and model
// name, mirroring ResolveSTT. Empty Default is an error (voice entry stays
// gated off).
func (c *Config) ResolveTTS() (*Provider, string, error) {
	d := c.TTS.Default
	if d == "" {
		return nil, "", fmt.Errorf("tts: no default configured")
	}
	var providerName, modelName string
	if before, after, ok := strings.Cut(d, "/"); ok {
		providerName, modelName = before, after
	} else {
		modelName = d
	}
	if providerName != "" {
		p := c.findProvider(providerName)
		if p == nil {
			return nil, "", fmt.Errorf("tts: provider %q not found", providerName)
		}
		if p.ProviderType() != ProviderTypeAudio {
			return nil, "", ErrNotAudioProvider
		}
		// "auto" delegates the model choice to the serving backend (speech.cpp
		// serves whichever synthesis model its args mounted), so no catalog
		// match is done and the model name resolves empty — the TTS client
		// omits the JSON field entirely in that case, which the serve accepts
		// for its only synthesis model.
		if modelName == "auto" {
			return p, "", nil
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched == "" {
			return nil, "", fmt.Errorf("tts: model %q not found in provider %q", modelName, p.Name)
		}
		return p, matched, nil
	}
	for i := range c.Providers {
		p := &c.Providers[i]
		if p.ProviderType() != ProviderTypeAudio {
			continue
		}
		matched := FindClosestMatch(modelName, p.ModelNames())
		if matched != "" {
			return p, matched, nil
		}
	}
	return nil, "", ErrNotAudioProvider
}

// BuildModelThinking builds the per-model effort baseline from config:
// legacy values are migrated by NormalizeThinkingMode, unknown values are
// warned about and skipped (that model falls back to auto). Shared by
// startup and the manual config reload.
func (c *Config) BuildModelThinking() map[string]llm.Effort {
	modelThinking := map[string]llm.Effort{}
	for i := range c.Providers {
		for _, name := range c.Providers[i].Models.Ordered() {
			mc, _ := c.Providers[i].Models.Get(name)
			if mc.Thinking == "" {
				continue
			}
			effort, ok := llm.NormalizeThinkingMode(mc.Thinking)
			if !ok {
				slog.Warn("config: unknown thinking value, ignoring", "model", name,
					"thinking", mc.Thinking, "valid", "none|auto|low|medium|high|max")
				continue
			}
			modelThinking[name] = effort
		}
	}
	return modelThinking
}

// findProvider finds a provider by name (exact match).
func (c *Config) findProvider(name string) *Provider {
	for i := range c.Providers {
		if c.Providers[i].Name == name {
			return &c.Providers[i]
		}
	}
	return nil
}

// normalizeModelName strips -_. separators and lowercases for fuzzy matching.
func normalizeModelName(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c == '-' || c == '_' || c == '.' {
			continue
		}
		b.WriteRune(c)
	}
	return strings.ToLower(b.String())
}

// FindClosestMatch finds the closest string from candidates using fuzzy
// search (character-order subsequence matching, case-insensitive,
// separator-agnostic). Used by /model (model name fuzzy match) and /engine
// (engine name fuzzy match). Returns empty string if no candidate matches.
func FindClosestMatch(input string, candidates []string) string {
	if input == "" || len(candidates) == 0 {
		return ""
	}
	ni := normalizeModelName(input)

	// Normalize candidates once, building a lookup slice.
	type entry struct {
		original string
		norm     string
	}
	entries := make([]entry, len(candidates))
	normCandidates := make([]string, len(candidates))
	for i, c := range candidates {
		e := entry{original: c, norm: normalizeModelName(c)}
		entries[i] = e
		normCandidates[i] = e.norm
	}

	ranks := fuzzy.RankFind(ni, normCandidates)
	if len(ranks) == 0 {
		return ""
	}
	// fuzzy.RankFind returns matches in candidate-list order, not sorted
	// by distance. Sort ascending so the closest match wins.
	sort.Slice(ranks, func(i, j int) bool {
		return ranks[i].Distance < ranks[j].Distance
	})
	return entries[ranks[0].OriginalIndex].original
}

// FindClosestMatchRank finds the best fuzzy match and returns its distance.
// Returns -1 if no candidate matches. Used for cross-provider selection
// where the globally closest match (across providers) wins.
func FindClosestMatchRank(input string, candidates []string) (model string, distance int) {
	if input == "" || len(candidates) == 0 {
		return "", -1
	}
	ni := normalizeModelName(input)

	type entry struct {
		original string
		norm     string
	}
	entries := make([]entry, len(candidates))
	normCandidates := make([]string, len(candidates))
	for i, c := range candidates {
		e := entry{original: c, norm: normalizeModelName(c)}
		entries[i] = e
		normCandidates[i] = e.norm
	}

	ranks := fuzzy.RankFind(ni, normCandidates)
	if len(ranks) == 0 {
		return "", -1
	}
	sort.Slice(ranks, func(i, j int) bool {
		return ranks[i].Distance < ranks[j].Distance
	})
	return entries[ranks[0].OriginalIndex].original, ranks[0].Distance
}

// settingsFileMu serializes read-modify-write cycles on settings.json across
// Save and SaveProviders (prevents lost updates between concurrent savers).
var settingsFileMu sync.Mutex

// Save writes the configuration back to the user settings file.
func (c *Config) Save() error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")

	raw := make(map[string]json.RawMessage)
	if existing, readErr := os.ReadFile(path); readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}

	modelJSON, _ := json.Marshal(c.Model)
	raw["model"] = modelJSON

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0644); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// SaveProviders replaces the "providers" key of ~/.gbot/settings.json with
// providers, preserving every other top-level key verbatim. When the file
// exists it is first copied byte-for-byte to settings.json.bak (overwriting a
// previous backup); the new content is then written to settings.json.tmp and
// renamed into place (atomic). File mode: preserved from the existing file,
// else 0600 (the file carries API keys).
func SaveProviders(providers []Provider) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")

	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}

	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}

	providersJSON, err := json.Marshal(providers)
	if err != nil {
		return err
	}
	raw["providers"] = providersJSON
	if err := repairDanglingDefault(raw, providers); err != nil {
		return err
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}

	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		// The backup must land before any write touches settings.json —
		// if it fails, abort rather than destroy the only good copy.
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}

	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// WriteFile applies the process umask (Termux runs with 0077), which would
	// silently drop the preserved bits; chmod is not umask-filtered.
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// repairDanglingDefault keeps model.default consistent with the providers
// list this save installs: deleting the default model (or its whole
// provider) would otherwise leave a dangling default that the next
// boot/reload trips over. Second line of defense — the degrade ladder
// already tolerates the dangling state; this keeps the file from encoding
// it. Only the "default" tier is repaired; other tiers dangle benignly
// (callers WARN and inherit the parent model). A valid default leaves the
// model bytes untouched (byte stability), a repaired one is rewritten.
func repairDanglingDefault(raw map[string]json.RawMessage, providers []Provider) error {
	specRaw, ok := raw["model"]
	if !ok {
		return nil
	}
	var spec ModelSpec
	if err := json.Unmarshal(specRaw, &spec); err != nil || spec["default"] == "" {
		return nil
	}
	providerName, modelName, hasSlash := strings.Cut(spec["default"], "/")
	if !hasSlash {
		// A bare default carries no provider prefix — resolveProviderModel
		// resolves it cross-provider — so the whole string is the model
		// name and ANY provider owning it keeps the default valid.
		modelName = spec["default"]
	}
	for i := range providers {
		if hasSlash && providers[i].Name != providerName {
			continue
		}
		if providers[i].Models.Has(modelName) {
			return nil
		}
	}
	repaired := false
	for i := range providers {
		p := &providers[i]
		// Viable = would boot into the provider map: resolvable key, real
		// models, not STT-only. A keyless provider would re-dangle the
		// default at the next boot, defeating the repair.
		if p.ProviderType() == ProviderTypeAudio || p.Models.Len() == 0 || p.ResolveKey() == "" {
			continue
		}
		spec["default"] = p.Name + "/" + p.FirstModelName()
		repaired = true
		break
	}
	if !repaired {
		delete(spec, "default")
		if len(spec) == 0 {
			delete(raw, "model")
			return nil
		}
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	raw["model"] = specJSON
	return nil
}

// SaveRemoteDevices replaces the "desktops" key of ~/.gbot/settings.json with
// devices, preserving every other top-level key verbatim, and drops the legacy
// "remote_desktop" key when present so the two never coexist. Same safety
// contract as SaveProviders (backup first, then atomic tmp+rename); mode is
// preserved from the existing file, else 0600 (the file carries VNC
// passwords). Validation lives in the HTTP handler, as providers does.
func SaveRemoteDevices(devices []RemoteDevice) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")

	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}

	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}

	devicesJSON, err := json.Marshal(devices)
	if err != nil {
		return err
	}
	raw["desktops"] = devicesJSON
	// raw is the existing file verbatim; the legacy key must be dropped or it
	// would linger beside desktops and resurrect stale devices on any future
	// load where desktops is absent (e.g. an empty-list PUT).
	delete(raw, "remote_desktop")

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}

	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		// The backup must land before any write touches settings.json —
		// if it fails, abort rather than destroy the only good copy.
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}

	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// See SaveProviders: chmod after WriteFile so a restrictive umask cannot
	// defeat the preserved mode.
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// SaveWeb merges the web section of ~/.gbot/settings.json: proxy is the
// reserved WebProxyKey value ("" removes it); engines entries set an engine
// key ("" removes the engine); engines absent from the request are preserved
// verbatim so a save from a stale UI never drops engines added elsewhere.
// Same safety contract as SaveProviders (backup first, atomic tmp+rename,
// mode preserved). An empty resulting map removes the "web" key.
func SaveWeb(proxy string, engines map[string]string) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")

	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}

	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// A corrupt file leaves raw as the fresh map above — map decoding
		// does not partially populate on truncation (verified empirically).
		_ = json.Unmarshal(existing, &raw)
	}

	web := make(map[string]string)
	_ = json.Unmarshal(raw["web"], &web)
	if proxy == "" {
		delete(web, WebProxyKey)
	} else {
		web[WebProxyKey] = proxy
	}
	for name, key := range engines {
		if key == "" {
			delete(web, name)
		} else {
			web[name] = key
		}
	}
	if len(web) == 0 {
		delete(raw, "web")
	} else {
		webJSON, err := json.Marshal(web)
		if err != nil {
			return err
		}
		raw["web"] = webJSON
	}

	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}

	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		// The backup must land before any write touches settings.json —
		// if it fails, abort rather than destroy the only good copy.
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}

	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// See SaveProviders: chmod after WriteFile so a restrictive umask cannot
	// defeat the preserved mode.
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// SaveDefaultModel sets the "default" tier of the model spec in the user
// settings file, preserving every other tier. Same safety contract as
// SaveProviders: backup first, then atomic tmp+rename, other keys verbatim.
// Sentinel errors from SaveDefaultModel — the caller maps them to 400s.
var (
	ErrUnknownProvider = errors.New("unknown provider")
	ErrUnknownModel    = errors.New("unknown model for provider")
)

func SaveDefaultModel(provider, model string) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")
	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}
	// Validate INSIDE the lock: checking against a pre-lock Load() (the old
	// handler-side validation) raced with a concurrent SaveProviders that
	// could remove the provider between check and write.
	var providers []Provider
	if pj, ok := raw["providers"]; ok {
		if err := json.Unmarshal(pj, &providers); err != nil {
			providers = nil
		}
	}
	known := false
	for _, p := range providers {
		if p.Name == provider {
			if !p.Models.Has(model) {
				return ErrUnknownModel
			}
			known = true
			break
		}
	}
	if !known {
		return ErrUnknownProvider
	}
	spec := make(ModelSpec)
	if old, ok := raw["model"]; ok {
		_ = json.Unmarshal(old, &spec)
	}
	spec["default"] = provider + "/" + model
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	raw["model"] = specJSON
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// See SaveProviders: chmod after WriteFile so a restrictive umask cannot
	// defeat the preserved mode.
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// UpsertAudioProvider adds or replaces one audio provider in settings.json's
// providers array, preserving every other key. Same file lock and backup
// then atomic rename contract as SaveSTTDefault below.
func UpsertAudioProvider(p Provider) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")
	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		_ = json.Unmarshal(existing, &raw)
	}
	var providers []Provider
	if pj, ok := raw["providers"]; ok {
		if err := json.Unmarshal(pj, &providers); err != nil {
			providers = nil
		}
	}
	replaced := false
	for i := range providers {
		if providers[i].Name == p.Name {
			providers[i] = p
			replaced = true
			break
		}
	}
	if !replaced {
		providers = append(providers, p)
	}
	providersJSON, err := json.Marshal(providers)
	if err != nil {
		return err
	}
	raw["providers"] = providersJSON
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.WriteFile(path+".bak", existing, mode); err != nil {
		return err
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// SaveSTTDefault sets stt.default in the user settings file, preserving every
// other key (including the rest of the stt object) verbatim. Same safety
// contract as SaveDefaultModel: validation inside the file lock, backup first,
// atomic tmp+rename. Sentinel errors map to 400s in the HTTP handler.
func SaveSTTDefault(provider, model string) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")
	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}
	var providers []Provider
	if pj, ok := raw["providers"]; ok {
		if err := json.Unmarshal(pj, &providers); err != nil {
			providers = nil
		}
	}
	known := false
	for _, p := range providers {
		if p.Name != provider {
			continue
		}
		if p.ProviderType() != ProviderTypeAudio {
			return ErrNotAudioProvider
		}
		// "auto" is a sentinel, not a catalog entry: the backend picks the
		// mounted model, so the Models.Has check does not apply.
		if model != "auto" && !p.Models.Has(model) {
			return ErrUnknownModel
		}
		known = true
		break
	}
	if !known {
		return ErrUnknownProvider
	}
	stt := make(map[string]string)
	if old, ok := raw["stt"]; ok {
		_ = json.Unmarshal(old, &stt)
	}
	stt["default"] = provider + "/" + model
	sttJSON, err := json.Marshal(stt)
	if err != nil {
		return err
	}
	raw["stt"] = sttJSON
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	// See SaveProviders: chmod after WriteFile so a restrictive umask cannot
	// defeat the preserved mode.
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// SaveTTSDefault sets tts.default and tts.voice in the user settings file,
// preserving every other key (including the rest of the tts object)
// verbatim. An empty voice removes the engine override (the backend's own
// default preset applies). Same safety contract as SaveSTTDefault (see
// there).
func SaveTTSDefault(provider, model, voice string) error {
	settingsFileMu.Lock()
	defer settingsFileMu.Unlock()
	configDir, err := ConfigDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(configDir, 0755); err != nil {
		return err
	}
	path := filepath.Join(configDir, "settings.json")
	existing, readErr := os.ReadFile(path)
	if readErr != nil && !os.IsNotExist(readErr) {
		return readErr
	}
	raw := make(map[string]json.RawMessage)
	if readErr == nil {
		// Corrupt JSON leaves raw as the fresh map above (see SaveWeb).
		_ = json.Unmarshal(existing, &raw)
	}
	var providers []Provider
	if pj, ok := raw["providers"]; ok {
		if err := json.Unmarshal(pj, &providers); err != nil {
			providers = nil
		}
	}
	known := false
	for _, p := range providers {
		if p.Name != provider {
			continue
		}
		if p.ProviderType() != ProviderTypeAudio {
			return ErrNotAudioProvider
		}
		if !p.Models.Has(model) {
			return ErrUnknownModel
		}
		known = true
		break
	}
	if !known {
		return ErrUnknownProvider
	}
	tts := make(map[string]string)
	if old, ok := raw["tts"]; ok {
		_ = json.Unmarshal(old, &tts)
	}
	tts["default"] = provider + "/" + model
	if voice == "" {
		delete(tts, "voice")
	} else {
		tts["voice"] = voice
	}
	ttsJSON, err := json.Marshal(tts)
	if err != nil {
		return err
	}
	raw["tts"] = ttsJSON
	data, err := json.MarshalIndent(raw, "", "  ")
	if err != nil {
		return err
	}
	mode := os.FileMode(0600)
	if readErr == nil {
		if info, statErr := os.Stat(path); statErr == nil {
			mode = info.Mode().Perm()
		}
		if err := os.WriteFile(path+".bak", existing, mode); err != nil {
			return err
		}
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, mode); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// ModelSpec is a map of named tiers to model strings
// (e.g. {"default":"zhipu/glm-5.2","lite":"minimax/minimax-3","pro":"zhipu/glm-5.1","max":"zhipu/glm-5.2"}).
// "default" is the main conversation model; other keys are tier names
// referenced by agents via model: <tier> in their frontmatter.
type ModelSpec map[string]string

// String returns the default model (the "default" key value, or "" if unset).
func (m ModelSpec) String() string {
	return m["default"]
}

// IsZero reports whether the spec is empty.
func (m ModelSpec) IsZero() bool {
	return len(m) == 0
}
