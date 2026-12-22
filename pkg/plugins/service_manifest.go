package plugins

import (
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

var (
	secretRefRe  = regexp.MustCompile(`\$\{secret:([A-Za-z0-9_-]+)\}`)
	serviceRefRe = regexp.MustCompile(`\$\{service\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\}`)
	anyRefRe     = regexp.MustCompile(`\$\{([^}]*)\}`)
	// binaryNameRe bounds the two path components a binary contributes to
	// its cache path.
	binaryNameRe = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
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
		// An unrecognized lifecycle would silently read as managed; the typo
		// must fail the manifest at load instead.
		switch spec.Lifecycle {
		case "", lifecycleManaged, lifecycleDetach:
		default:
			return fmt.Errorf(`service %s: lifecycle must be "managed" or "detach", got %q`, id, spec.Lifecycle)
		}
		// argsFile drives the binary spawn; beside an image it is dead config
		// the daemon would silently ignore.
		if spec.ArgsFile && spec.Binary == nil {
			return fmt.Errorf("service %s: argsFile belongs to the binary shape, not an image", id)
		}
		// detach is the local process's ownership; a container's lifecycle is
		// compose's, so beside an image it is dead config the same way.
		if spec.Lifecycle == lifecycleDetach && spec.Binary == nil {
			return fmt.Errorf(`service %s: lifecycle %q belongs to the binary shape, not an image`, id, spec.Lifecycle)
		}
		// Exactly one kind per service: a binary runs as a local process, an
		// image runs under docker compose.
		switch {
		case spec.Binary != nil && spec.Image != "":
			return fmt.Errorf("service %s: binary and image are mutually exclusive", id)
		case spec.Binary != nil:
			// Volume/ports are image-shape fields; a binary declaration with
			// them is dead config the daemon would silently ignore.
			if spec.Volume != nil || len(spec.Ports) > 0 {
				return fmt.Errorf("service %s: volume and ports belong to the image shape, not a binary", id)
			}
			if err := validateBinary(id, spec.Binary); err != nil {
				return err
			}
			health := spec.Health
			if !strings.HasPrefix(health, "/") || strings.Contains(health, "://") {
				return fmt.Errorf("service %s: health must be a path starting with /, got %q", id, health)
			}
			if d := spec.DataDir; d != "" {
				if filepath.IsAbs(d) || filepath.Clean(d) != d || d == "." || d == ".." ||
					strings.HasPrefix(d, ".."+string(filepath.Separator)) || strings.Contains(d, "${") {
					return fmt.Errorf("service %s: dataDir must be a clean relative path, got %q", id, d)
				}
			}
		case spec.Image != "":
			if err := validateServicePorts(id, spec); err != nil {
				return err
			}
			if spec.Volume != nil {
				from := substitutePluginVars(spec.Volume.From, pluginRoot, dataDir, CacheDir(), WebProxy())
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
		default:
			return fmt.Errorf("service %s: binary or image is required", id)
		}
		for _, key := range slices.Sorted(maps.Keys(spec.Env)) {
			v := spec.Env[key]
			if key == "" {
				return fmt.Errorf("service %s: env key must not be empty", id)
			}
			// The value becomes a single-quoted compose.env line.
			if spec.Image != "" && strings.ContainsAny(v, "'\n\r") {
				return fmt.Errorf("service %s: env %s must be a single line without quotes", id, key)
			}
			for _, match := range serviceRefRe.FindAllStringSubmatch(v, -1) {
				if match[1] != id {
					return fmt.Errorf("service %s: env %s may only reference its own service, got %s", id, key, match[0])
				}
				if spec.Image != "" {
					switch match[2] {
					case "proxyOrigin", "proxyPort":
					case "hostPort":
						return fmt.Errorf("service %s: env %s cannot use %s: the host port is unknown until the container is up", id, key, match[0])
					default:
						return fmt.Errorf("service %s: env %s: unknown placeholder %s", id, key, match[0])
					}
					continue
				}
				switch match[2] {
				case "proxyOrigin", "proxyPort", "hostPort":
				case "dataDir":
					// A static fact of the manifest: refused here rather than
					// resolving to an empty string at spawn time.
					if spec.DataDir == "" {
						return fmt.Errorf("service %s: env %s: %s needs a dataDir declaration", id, key, match[0])
					}
				default:
					return fmt.Errorf("service %s: env %s: unknown placeholder %s", id, key, match[0])
				}
			}
		}
		if spec.Console != nil {
			if spec.Image != "" && spec.Console.Port != spec.Ports[0].Container {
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

func validateBinary(id string, b *ServiceBinary) error {
	if b == nil {
		return fmt.Errorf("service %s: binary is required", id)
	}
	if !binaryNameRe.MatchString(b.Name) {
		return fmt.Errorf("service %s: binary.name must be a file name, got %q", id, b.Name)
	}
	if !binaryNameRe.MatchString(b.Version) {
		return fmt.Errorf("service %s: binary.version must be a file name, got %q", id, b.Version)
	}
	// url/sha256sums are the release-download pair: either both present or
	// both absent (a locally built binary has neither and is only looked up
	// in the bin dir). One without the other would make an installer fetch
	// unverifiable bytes or verify against a missing list.
	if (b.URL == "") != (b.SHA256Sums == "") {
		return fmt.Errorf("service %s: binary.url and binary.sha256sums must be given together", id)
	}
	for _, field := range []struct{ key, raw string }{{"url", b.URL}, {"sha256sums", b.SHA256Sums}} {
		if field.raw == "" {
			continue
		}
		u, err := url.Parse(field.raw)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("service %s: binary.%s must be an http(s) URL", id, field.key)
		}
	}
	// The platform tokens are expanded at download time; nothing else may
	// stay unresolved in a URL.
	for _, match := range anyRefRe.FindAllStringSubmatch(b.URL, -1) {
		switch match[1] {
		case "OS", "ARCH", "EXE":
		default:
			return fmt.Errorf("service %s: binary.url: unknown placeholder %s", id, match[0])
		}
	}
	return nil
}

// cleanWithin reports whether p (after cleaning) is a strict descendant of dir.
// Lexical only, no I/O, so it is safe at load time.
func cleanWithin(dir, p string) bool {
	return strings.HasPrefix(filepath.Clean(p), filepath.Clean(dir)+string(filepath.Separator))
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
