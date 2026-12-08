// Header model: the MIDL shapes uia-gen reads. Plain-text parsing only —
// the generator runs on Linux, far from any Windows SDK.

package main

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

type cParam struct {
	cType string // cleaned: "PROPERTYID", "IUIAutomationElement **", "void **"
	name  string
}

type cMethod struct {
	ret    string
	name   string
	params []cParam // without This
}

type cIface struct {
	name    string
	iid     string
	base    string
	methods []cMethod // vtable order, QueryInterface first
}

type guidParts struct {
	d1     uint32
	d2, d3 uint16
	d4     [8]byte
}

type propKeyParts struct {
	fmt guidParts
	pid uint32
}

type header struct {
	path     string
	ifaces   map[string]*cIface   // interface name -> decl
	classes  map[string]string    // class name -> uuid string
	guids    map[string]guidParts // DEFINE_GUID name -> parts
	propkeys map[string]propKeyParts
}

func parseHeader(path string) (*header, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(raw), "\n")
	h := &header{
		path:     path,
		ifaces:   map[string]*cIface{},
		classes:  map[string]string{},
		guids:    map[string]guidParts{},
		propkeys: map[string]propKeyParts{},
	}
	// MIDL_INTERFACE("uuid") followed by "Iface : public Base".
	midlRe := regexp.MustCompile(`^\s*MIDL_INTERFACE\("([0-9A-Fa-f-]{36})"\)\s*$`)
	deriveRe := regexp.MustCompile(`^\s*(\w+)\s*:\s*public\s+(\w+)\s*$`)
	for i := 0; i < len(lines); i++ {
		if m := midlRe.FindStringSubmatch(lines[i]); m != nil {
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				if d := deriveRe.FindStringSubmatch(lines[j]); d != nil {
					h.ifaces[d[1]] = &cIface{name: d[1], iid: m[1], base: d[2]}
					i = j
					break
				}
			}
		}
	}
	// class DECLSPEC_UUID("uuid") followed by "Name;".
	clsRe := regexp.MustCompile(`^\s*class DECLSPEC_UUID\("([0-9A-Fa-f-]{36})"\)\s*$`)
	nameRe := regexp.MustCompile(`^\s*(\w+);\s*$`)
	for i := 0; i < len(lines); i++ {
		if m := clsRe.FindStringSubmatch(lines[i]); m != nil {
			for j := i + 1; j < len(lines) && j <= i+3; j++ {
				if n := nameRe.FindStringSubmatch(lines[j]); n != nil {
					h.classes[n[1]] = strings.ToLower(m[1])
					i = j
					break
				}
			}
		}
	}
	if err := h.parseVtables(lines); err != nil {
		return nil, err
	}
	if err := h.parseDefines(lines); err != nil {
		return nil, err
	}
	return h, nil
}

var (
	vtOpenRe = regexp.MustCompile(`^\s*typedef struct (\w+)Vtbl\s*$`)
	memRe    = regexp.MustCompile(`^\s*(?:/\*\s*[\w\s\[\]-]*\s*\*/\s*)?([A-Za-z_][A-Za-z0-9_]*?)\s*\(\s*STDMETHODCALLTYPE\s*\*\s*(\w+)\s*\)\s*\(`)
)

func (h *header) parseVtables(lines []string) error {
	for i := 0; i < len(lines); i++ {
		m := vtOpenRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		ifaceName := m[1]
		iface, ok := h.ifaces[ifaceName]
		if !ok {
			// Vtables for interfaces declared elsewhere are noise; the emitted
			// interfaces are hard-checked by checkSlots/findIface below.
			continue
		}
		i++
		var member []string
		done := false
		for ; i < len(lines) && !done; i++ {
			line := strings.TrimRight(lines[i], "\r")
			if strings.Contains(line, "} "+ifaceName+"Vtbl") {
				done = true
				break
			}
			if memRe.MatchString(line) {
				member = []string{line}
				if strings.HasSuffix(strings.TrimSpace(line), ");") {
					// One-line member (not the MIDL house style, but legal).
					meth, err := parseMember(h.path, ifaceName, member)
					if err != nil {
						continue // non-emitted interface noise; resolve() hard-checks ours
					}
					iface.methods = append(iface.methods, meth)
					member = nil
				}
				continue
			}
			if len(member) == 0 {
				continue // BEGIN_INTERFACE etc.
			}
			member = append(member, line)
			if strings.HasSuffix(strings.TrimSpace(line), ");") {
				meth, err := parseMember(h.path, ifaceName, member)
				if err != nil {
					member = nil
					continue
				}
				iface.methods = append(iface.methods, meth)
				member = nil
			}
		}
		if len(iface.methods) == 0 {
			return fmt.Errorf("%s: vtable %s parsed empty", h.path, ifaceName)
		}
	}
	return nil
}

func parseMember(path, iface string, lines []string) (cMethod, error) {
	full := strings.Join(lines, " ")
	loc := memRe.FindStringSubmatchIndex(full)
	if loc == nil {
		return cMethod{}, fmt.Errorf("%s: %s member does not match the MIDL shape: %q", path, iface, truncate(full, 120))
	}
	ret, name := full[loc[2]:loc[3]], full[loc[4]:loc[5]]
	body := full[loc[1]:]
	end := strings.LastIndex(body, ");")
	if end < 0 {
		return cMethod{}, fmt.Errorf("%s: %s.%s unterminated", path, iface, name)
	}
	var params []cParam
	for _, chunk := range splitTopLevel(body[:end]) {
		p, err := parseParam(chunk)
		if err != nil {
			return cMethod{}, fmt.Errorf("%s: %s.%s: %v", path, iface, name, err)
		}
		params = append(params, p)
	}
	// The leading This pointer is the interface itself, not a call argument.
	if len(params) == 0 || params[0].cType != iface+"*" {
		return cMethod{}, fmt.Errorf("%s: %s.%s first param is %+v, want This (%s*)", path, iface, name, params, iface)
	}
	return cMethod{ret: cleanType(ret), name: name, params: params[1:]}, nil
}

// splitTopLevel splits a parameter list at commas outside parentheses
// (_Out_writes_to_(celt, *pceltFetched) must survive).
func splitTopLevel(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	out = append(out, s[start:])
	var res []string
	for _, c := range out {
		if strings.TrimSpace(stripComments(c)) != "" {
			res = append(res, c)
		}
	}
	return res
}

func parseParam(chunk string) (cParam, error) {
	cleaned := stripComments(chunk)
	cleaned = regexp.MustCompile(`__[A-Za-z][A-Za-z0-9_]*(\([^()]*\))?`).ReplaceAllString(cleaned, " ")
	// SAL annotation macros — restricted to the known families so a param
	// *named* like _prpcmsg survives.
	cleaned = regexp.MustCompile(`_((In|Out|Deref|Pre|Post|Ret|When|At|Strict|Success|Fail|Field|Reserved|Guard|COM)[A-Za-z0-9_]*)(\([^()]*\))?`).ReplaceAllString(cleaned, " ")
	cleaned = strings.Join(strings.Fields(cleaned), " ")
	if cleaned == "" {
		return cParam{}, fmt.Errorf("empty parameter")
	}
	fields := strings.Fields(cleaned)
	last := fields[len(fields)-1]
	stars := strings.Count(last, "*")
	name := strings.TrimLeft(last, "*")
	if name == "" {
		return cParam{}, fmt.Errorf("parameter without a name: %q", chunk)
	}
	typ := strings.Join(fields[:len(fields)-1], " ")
	typ = strings.TrimPrefix(typ, "enum ")
	typ = strings.TrimPrefix(typ, "const ")
	typ = strings.ReplaceAll(typ+" "+strings.Repeat("*", stars), " *", "*")
	return cParam{cType: strings.TrimSpace(typ), name: name}, nil
}

func cleanType(s string) string {
	s = stripComments(s)
	s = strings.TrimPrefix(strings.TrimSpace(s), "enum ")
	return strings.TrimSpace(s)
}

var commentRe = regexp.MustCompile(`/\*.*?\*/`)

func stripComments(s string) string { return commentRe.ReplaceAllString(s, " ") }

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// parseDefines reads DEFINE_GUID(name, 0x.., ..., 0x..); and
// DEFINE_PROPERTYKEY(name, ..., pid); blocks (single- or multi-line).
func (h *header) parseDefines(lines []string) error {
	defRe := regexp.MustCompile(`^\s*DEFINE_(GUID|PROPERTYKEY)\(\s*(\w+)\s*,`)
	numRe := regexp.MustCompile(`0[xX][0-9A-Fa-f]+|\b\d+\b`)
	var acc []string
	flush := func() error {
		if len(acc) == 0 {
			return nil
		}
		full := stripComments(strings.Join(acc, " "))
		acc = nil
		m := defRe.FindStringSubmatch(full)
		if m == nil {
			return nil
		}
		nums := numRe.FindAllString(full, -1)
		if len(nums) < 11 || (m[1] == "PROPERTYKEY" && len(nums) < 12) {
			return fmt.Errorf("%s: %s %s: only %d numeric parts", h.path, m[1], m[2], len(nums))
		}
		part := func(i int) uint64 {
			s := nums[i]
			if strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X") {
				v, _ := strconv.ParseUint(s[2:], 16, 64)
				return v
			}
			v, _ := strconv.ParseUint(s, 10, 64)
			return v
		}
		var g guidParts
		g.d1, g.d2, g.d3 = uint32(part(0)), uint16(part(1)), uint16(part(2))
		for i := 0; i < 8; i++ {
			g.d4[i] = byte(part(3 + i))
		}
		if m[1] == "GUID" {
			h.guids[m[2]] = g
		} else {
			h.propkeys[m[2]] = propKeyParts{fmt: g, pid: uint32(part(11))}
		}
		return nil
	}
	inDirective := false
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		// propkey.h #defines the DEFINE_PROPERTYKEY macro itself (including
		// multi-line continuations); only real invocations are GUID data.
		if inDirective {
			inDirective = strings.HasSuffix(trimmed, "\\")
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			inDirective = strings.HasSuffix(trimmed, "\\")
			continue
		}
		isDef := defRe.MatchString(line)
		if isDef {
			if err := flush(); err != nil {
				return err
			}
			acc = []string{line}
		} else if len(acc) > 0 {
			acc = append(acc, line)
		} else {
			continue
		}
		if strings.HasSuffix(strings.TrimSpace(line), ");") {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	return flush()
}

func (g guidParts) String() string {
	return fmt.Sprintf("%08x-%04x-%04x-%02x%02x-%02x%02x%02x%02x%02x%02x",
		g.d1, g.d2, g.d3, g.d4[0], g.d4[1], g.d4[2], g.d4[3], g.d4[4], g.d4[5], g.d4[6], g.d4[7])
}

// parseGUIDString converts a MIDL hex-string GUID to its numeric parts.
func parseGUIDString(s string) (guidParts, error) {
	var g guidParts
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return g, fmt.Errorf("malformed GUID %q", s)
	}
	u32 := func(str string) (uint64, error) { return strconv.ParseUint(str, 16, 32) }
	v, err := u32(s[0:8])
	if err != nil {
		return g, err
	}
	g.d1 = uint32(v)
	if v, err = u32(s[9:13]); err != nil {
		return g, err
	}
	g.d2 = uint16(v)
	if v, err = u32(s[14:18]); err != nil {
		return g, err
	}
	g.d3 = uint16(v)
	// Data4 skips the dash at s[23]: the first pair starts at 19, the rest
	// at 24.
	for i := 0; i < 8; i++ {
		pos := 19 + i*2
		if i >= 2 {
			pos = 24 + (i-2)*2
		}
		if v, err = u32(s[pos : pos+2]); err != nil {
			return g, err
		}
		g.d4[i] = byte(v)
	}
	return g, nil
}
