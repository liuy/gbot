package plugins

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	secretRefRe  = regexp.MustCompile(`\$\{secret:([A-Za-z0-9_-]+)\}`)
	serviceRefRe = regexp.MustCompile(`\$\{service\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\}`)
)

// SecretRefs lists every ${secret:name} the manifest references, sorted and
// deduplicated, so the Manager generates exactly those files. Computed per
// call rather than stored: a field and a method cannot share a name.
func (m *PluginManifest) SecretRefs() []string {
	seen := map[string]bool{}
	var refs []string
	collect := func(s string) {
		for _, match := range secretRefRe.FindAllStringSubmatch(s, -1) {
			if !seen[match[1]] {
				seen[match[1]] = true
				refs = append(refs, match[1])
			}
		}
	}
	for _, spec := range m.Services {
		if spec == nil {
			continue
		}
		for _, v := range spec.Env {
			collect(v)
		}
	}
	for _, raw := range m.McpServers {
		collect(string(raw))
	}
	slices.Sort(refs)
	return refs
}

// validate enforces the services declaration so a broken one fails the
// manifest at load time (the plugin is then skipped like any bad plugin.json)
// instead of reaching the Manager. Only lexical checks: no file is touched.
func (m *PluginManifest) validate(pluginRoot string) error {
	dataDir := PluginDataDir(filepath.Base(pluginRoot))

	declared := map[string]bool{}
	declaredSecrets := map[string]bool{}
	for id, spec := range m.Services {
		declared[id] = true
		if spec != nil {
			for _, v := range spec.Env {
				for _, match := range secretRefRe.FindAllStringSubmatch(v, -1) {
					declaredSecrets[match[1]] = true
				}
			}
		}
	}

	for _, id := range slices.Sorted(maps.Keys(m.Services)) {
		spec := m.Services[id]
		if spec == nil {
			return fmt.Errorf("service %s: empty declaration", id)
		}
		if spec.Image == "" {
			return fmt.Errorf("service %s: image is required", id)
		}
		if err := validateServicePorts(id, spec); err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
			v := spec.Env[key]
			// The value becomes a single-quoted compose.env line.
			if strings.ContainsAny(v, "'\n\r") {
				return fmt.Errorf("service %s: env %s must be a single line without quotes", id, key)
			}
			for _, match := range serviceRefRe.FindAllStringSubmatch(v, -1) {
				if match[1] != id {
					return fmt.Errorf("service %s: env %s may only reference its own service, got %s", id, key, match[0])
				}
				switch match[2] {
				case "proxyOrigin", "proxyPort":
				case "hostPort":
					return fmt.Errorf("service %s: env %s cannot use %s: the host port is unknown until the container is up", id, key, match[0])
				default:
					return fmt.Errorf("service %s: env %s: unknown placeholder %s", id, key, match[0])
				}
			}
		}
		if spec.Volume != nil {
			from := substitutePluginVars(spec.Volume.From, pluginRoot, dataDir, CacheDir())
			if !filepath.IsAbs(from) {
				return fmt.Errorf("service %s: volume.from must be an absolute path, got %q", id, spec.Volume.From)
			}
			if !cleanWithin(dataDir, from) {
				return fmt.Errorf("service %s: volume.from must be inside %s", id, dataDir)
			}
			if !filepath.IsAbs(spec.Volume.To) {
				return fmt.Errorf("service %s: volume.to must be an absolute path, got %q", id, spec.Volume.To)
			}
		}
		if spec.Console != nil {
			if spec.Console.Port != spec.Ports[0].Container {
				return fmt.Errorf("service %s: console.port %d must equal ports[0].container %d", id, spec.Console.Port, spec.Ports[0].Container)
			}
			if !declaredSecrets[spec.Console.Token] {
				return fmt.Errorf("service %s: console.token %q is not declared as a ${secret:%s} in any service env", id, spec.Console.Token, spec.Console.Token)
			}
		}
	}

	// The MCP block may only name services and secrets the services declare:
	// a typo would otherwise surface as a permanently "unresolved" server.
	check := func(block map[string]json.RawMessage) error {
		for _, name := range slices.Sorted(maps.Keys(block)) {
			s := string(block[name])
			for _, match := range serviceRefRe.FindAllStringSubmatch(s, -1) {
				if !declared[match[1]] {
					return fmt.Errorf("mcp server %q: %s references an undeclared service", name, match[0])
				}
			}
			for _, match := range secretRefRe.FindAllStringSubmatch(s, -1) {
				if !declaredSecrets[match[1]] {
					return fmt.Errorf("mcp server %q: %s is not declared in any service env", name, match[0])
				}
			}
		}
		return nil
	}
	return check(m.McpServers)
}

func validateServicePorts(id string, spec *ServiceSpec) error {
	if len(spec.Ports) == 0 {
		return fmt.Errorf("service %s: ports[0] is required (the managed endpoint)", id)
	}
	for i, p := range spec.Ports {
		if p.Container < 1 || p.Container > 65535 {
			return fmt.Errorf("service %s: ports[%d].container %d must be 1-65535", id, i, p.Container)
		}
		if p.HostPort < 0 || p.HostPort > 65535 {
			return fmt.Errorf("service %s: ports[%d].hostPort %d must be 0 or 1-65535", id, i, p.HostPort)
		}
		if i == 0 {
			if p.HostIP != "127.0.0.1" {
				return fmt.Errorf("service %s: ports[0].hostIp must be 127.0.0.1 (probed on loopback), got %q", id, p.HostIP)
			}
			continue
		}
		if net.ParseIP(p.HostIP) == nil {
			return fmt.Errorf("service %s: ports[%d].hostIp %q is not an IP address", id, i, p.HostIP)
		}
	}
	return nil
}

// cleanWithin reports whether p (after cleaning) is a strict descendant of dir.
// Lexical only, no I/O, so it is safe at load time.
func cleanWithin(dir, p string) bool {
	return strings.HasPrefix(filepath.Clean(p), filepath.Clean(dir)+string(filepath.Separator))
}

// resolveWithin is cleanWithin over the real directory tree: both dir and the
// deepest existing ancestor of p go through EvalSymlinks, and the remainder of
// p is appended back (EvalSymlinks(p) itself fails while p does not exist
// yet). The Manager runs it before MkdirAll so a symlinked ancestor cannot
// aim the creation outside the data dir. Both paths are absolute, so walking
// up from p always reaches an existing ancestor (the root at the latest).
// A refusal never returns a path.
func resolveWithin(dir, p string) (string, bool) {
	dataDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	anc := p
	for {
		if _, err := os.Lstat(anc); err == nil {
			break
		}
		anc = filepath.Dir(anc)
	}
	resolvedAnc, err := filepath.EvalSymlinks(anc)
	if err != nil {
		return "", false
	}
	resolved := filepath.Join(resolvedAnc, strings.TrimPrefix(p, anc))
	if !cleanWithin(dataDir, resolved) {
		return "", false
	}
	return resolved, true
}
