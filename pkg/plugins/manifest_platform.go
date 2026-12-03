package plugins

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"sort"
)

// platformKey is the GOOS the loader selects a platforms override for; a var
// so a Linux test can resolve the shipped browser manifest's windows branch.
var platformKey = runtime.GOOS

// errParseManifest marks a document that is not a JSON object at all: the
// file never got as far as the platform override, so LoadManifest reports it
// as the plain parse failure it always did.
var errParseManifest = errors.New("parse manifest")

// applyPlatformOverride deep-merges platforms[goos] over raw and returns the
// resolved document. Objects merge key by key; arrays and scalars replace, so a
// platform overrides one env entry without restating a command's args.
//
// A manifest without an override for goos comes back as its own bytes: a round
// trip through map[string]any sorts every key, and the apps manifest's
// mcpServers block is compared in file key order downstream.
func applyPlatformOverride(raw []byte, goos string) ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("%w: %w", errParseManifest, err)
	}
	rawPlatforms, ok := doc["platforms"]
	if !ok {
		return raw, nil
	}
	platforms, ok := rawPlatforms.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("platforms must be an object")
	}
	// Every entry is checked, not only this goos's: a malformed override for
	// another platform is a manifest error on every machine that reads it.
	keys := make([]string, 0, len(platforms))
	for key := range platforms {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, ok := platforms[key].(map[string]any); !ok {
			return nil, fmt.Errorf("platforms.%s must be an object", key)
		}
	}
	override, ok := platforms[goos]
	if !ok {
		return raw, nil
	}
	delete(doc, "platforms")
	out, err := json.Marshal(deepMerge(doc, override.(map[string]any)))
	if err != nil {
		return nil, fmt.Errorf("encode manifest: %w", err)
	}
	return out, nil
}

// deepMerge folds override into a copy of base: both objects merge key by key,
// anything else (arrays, scalars, null) replaces the base value wholesale.
func deepMerge(base, override map[string]any) map[string]any {
	out := make(map[string]any, len(base)+len(override))
	maps.Copy(out, base)
	for key, value := range override {
		if baseObj, ok := out[key].(map[string]any); ok {
			if overrideObj, ok := value.(map[string]any); ok {
				out[key] = deepMerge(baseObj, overrideObj)
				continue
			}
		}
		out[key] = value
	}
	return out
}
