// Command uia-gen regenerates the COM vtable layer (pkg/cua/engine/uia/
// vt_gen.go, pkg/cua/engine/launch/vt_gen.go) from the vendored MIDL headers
// in pkg/cua/engine/uia/testdata/. It runs on Linux: plain-text parsing
// only, stdlib only. The committed output is the source of truth at build
// time; generation is a one-time step per upstream-header upgrade.
//
// Guarantees enforced before anything is written:
//   - every wrapper spec must resolve to an interface+method in the header
//     (a renamed upstream method fails generation instead of mis-emitting);
//   - the slot index of every wrapped method must equal the live-validated
//     pin table (specs.go slotPin — a header reordering fails generation);
//   - every parsed GUID must equal the live-validated value (guidPin);
//   - every header parameter is either forwarded from a Go argument or pinned
//     by an explicit spec entry, so a dropped positional argument (the
//     hand-written ActivateApplication bug) cannot compile past resolve.
//
// Out params marshal through correctly sized buffers derived from the type
// map, so the hand-written bug classes (undersized out slots, string-parsed
// GUIDs) are structurally impossible in the output.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
)

func main() {
	hdrDir := flag.String("hdr", "", "directory holding the vendored MIDL headers")
	uiaOut := flag.String("uia-out", "", "path of the generated uia file")
	launchOut := flag.String("launch-out", "", "path of the generated launch file")
	flag.Parse()
	root := repoRoot()
	if *hdrDir == "" {
		*hdrDir = filepath.Join(root, "pkg", "cua", "engine", "uia", "testdata")
	}
	if *uiaOut == "" {
		*uiaOut = filepath.Join(root, "pkg", "cua", "engine", "uia", "vt_gen.go")
	}
	if *launchOut == "" {
		*launchOut = filepath.Join(root, "pkg", "cua", "engine", "launch", "vt_gen.go")
	}
	run(*hdrDir, *uiaOut, *launchOut)
}

// run is the generation pipeline main() drives (split out for the tests).
func run(hdrDir, uiaOut, launchOut string) {
	headers := map[string]*header{}
	for _, name := range []string{"UIAutomationClient.h", "ShObjIdl_core.h", "ObjIdl.h", "ShlGuid.h", "propkey.h"} {
		h, err := parseHeader(filepath.Join(hdrDir, name))
		if err != nil {
			fatal("parse %s: %v", name, err)
		}
		headers[name] = h
	}
	headersAll = headers
	checkGUIDPins(headers)

	uiaWrappers := uiaSpecs()
	launchWrappers := launchSpecs()
	checkSlots(headers, uiaWrappers, launchWrappers)

	writeGo(uiaOut, emitUia(headers, uiaWrappers))
	writeGo(launchOut, emitLaunch(headers, launchWrappers))
	fmt.Printf("uia-gen: wrote %s and %s\n", uiaOut, launchOut)
}

// exitOnFatal is false under test so fatal() panics (recoverable) instead of
// exiting the test process.
var exitOnFatal = true

type fatalPanic struct{ msg string }

func (e fatalPanic) Error() string { return e.msg }

func fatal(f string, a ...any) {
	msg := fmt.Sprintf("uia-gen: "+f, a...)
	fmt.Fprintln(os.Stderr, msg)
	if exitOnFatal {
		os.Exit(1)
	}
	panic(fatalPanic{msg})
}

func repoRoot() string {
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		fatal("cannot locate repo root (runtime.Caller failed); pass -hdr/-uia-out/-launch-out")
	}
	return filepath.Join(filepath.Dir(file), "..", "..", "..")
}

func writeGo(path string, src []byte) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fatal("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, src, 0o644); err != nil {
		fatal("write %s: %v", path, err)
	}
}

// headersAll is the parse result resolve() reads; set once in main.
var headersAll map[string]*header

func findIface(headers map[string]*header, name string) *cIface {
	for _, h := range headers {
		if it, ok := h.ifaces[name]; ok {
			return it
		}
	}
	fatal("interface %s not found in any header", name)
	return nil
}

func checkGUIDPins(headers map[string]*header) {
	lookup := func(cName string) (string, bool) {
		for _, h := range headers {
			if iid, ok := h.ifaces[cName]; ok {
				return strings.ToLower(iid.iid), true
			}
			if cls, ok := h.classes[cName]; ok {
				return cls, true
			}
			if g, ok := h.guids[cName]; ok {
				return g.String(), true
			}
			if pk, ok := h.propkeys[cName]; ok {
				return pk.fmt.String() + ":" + strconv.FormatUint(uint64(pk.pid), 10), true
			}
		}
		return "", false
	}
	names := make([]string, 0, len(guidPin))
	for n := range guidPin {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		got, ok := lookup(name)
		if !ok {
			fatal("GUID %s not found in any header", name)
		}
		if got != guidPin[name] {
			fatal("GUID %s = %s in the header, want the live-validated %s", name, got, guidPin[name])
		}
	}
}

func checkSlots(headers map[string]*header, specLists ...[]wrapperSpec) {
	slotOf := func(iface, method string) (int, error) {
		for _, h := range headers {
			if it, ok := h.ifaces[iface]; ok {
				for i, m := range it.methods {
					if m.name == method {
						return i, nil
					}
				}
				return 0, fmt.Errorf("method %s not found in %s", method, iface)
			}
		}
		return 0, fmt.Errorf("interface %s not found in any header", iface)
	}
	seen := map[string]bool{}
	for _, list := range specLists {
		for _, s := range list {
			if s.recv == "" {
				continue
			}
			got, err := slotOf(s.iface, s.method)
			if err != nil {
				fatal("wrapper %s.%s: %v", s.iface, s.method, err)
			}
			key := s.iface + "." + s.method
			if seen[key] {
				fatal("duplicate wrapper spec %s", key)
			}
			seen[key] = true
			want, ok := slotPin[key]
			if !ok {
				fatal("wrapper %s has no slot pin: a spec without a live-validated slot is not locked (reconcile the header before adding it)", key)
			}
			if got != want {
				fatal("%s.%s is slot %d in the header, want the live-validated %d (the header moved — reconcile before regenerating)", s.iface, s.method, got, want)
			}
		}
	}
}

// resolve validates one spec against the parsed header and returns the
// method's slot. It is the structural guarantee that every header parameter
// is accounted for.
func resolve(s wrapperSpec) (int, *cIface, *cMethod) {
	it := findIface(headersAll, s.iface)
	slot, m := -1, (*cMethod)(nil)
	for i := range it.methods {
		if it.methods[i].name == s.method {
			slot, m = i, &it.methods[i]
			break
		}
	}
	if m == nil {
		fatal("method %s not found in %s", s.method, s.iface)
	}

	inKinds := map[int]paramKind{}
	outCount := 0
	for pi, p := range m.params {
		k, err := kindOf(p.cType)
		if err != nil {
			fatal("spec %s.%s param %d (%s %s): %v", s.iface, s.method, pi, p.cType, p.name, err)
		}
		if isOutKind(k) {
			outCount++
			continue
		}
		inKinds[pi] = k
	}
	fixedIdx := map[int]bool{}
	if s.shape != "custom" {
		// Customs own their bodies; the coverage equation is the generic
		// shapes' structural guarantee.
		for _, f := range s.fixed {
			if _, in := inKinds[f.idx]; !in {
				fatal("spec %s.%s pins param %d, which is an out param or out of range", s.iface, s.method, f.idx)
			}
			if fixedIdx[f.idx] {
				fatal("spec %s.%s pins param %d twice", s.iface, s.method, f.idx)
			}
			fixedIdx[f.idx] = true
		}
		if len(inKinds)-len(s.fixed) != len(s.goArgs) {
			fatal("spec %s.%s: %d in-params, %d pinned, but %d Go args", s.iface, s.method, len(inKinds), len(s.fixed), len(s.goArgs))
		}
		g := 0
		for pi := 0; pi < len(m.params); pi++ {
			k, in := inKinds[pi]
			if !in || fixedIdx[pi] {
				continue
			}
			if s.goArgs[g].goType != kindGoType[k] {
				fatal("spec %s.%s arg %s has Go type %s, header implies %s (%s %s)",
					s.iface, s.method, s.goArgs[g].name, s.goArgs[g].goType, kindGoType[k], m.params[pi].cType, m.params[pi].name)
			}
			g++
		}
	}
	// Shapes marshal exactly one trailing out param (bool marshals none);
	// customs own their bodies and are exempt from the count check.
	switch {
	case s.shape == "bool":
		if outCount != 0 {
			fatal("spec %s.%s shape bool wants no out params, header has %d", s.iface, s.method, outCount)
		}
	case s.shape != "custom":
		if outCount != 1 {
			fatal("spec %s.%s shape %s wants exactly one out param, header has %d", s.iface, s.method, s.shape, outCount)
		}
	}
	return slot, it, m
}
