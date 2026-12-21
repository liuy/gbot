// host.dataDir / host.bin / host.procRSS: the filesystem face of the protocol
// host. dataDir names where a plugin's private files live; bin answers where
// a managed binary would be found (without ever launching it); procRSS reads
// a process's resident set. Everything here is read-only — the one write
// channel a plugin's config has is the wui's config PUT, not this API.
package plugins

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/dop251/goja"
)

// hostBinPath is where host.bin looks a binary up: ~/.gbot/bin is the
// established home of managed service binaries (binDir() in service_binary.go
// is the path authority), but binDir() reads the real HOME and cannot be
// pointed at a test HOME, so the pure builder takes home as an argument.
func hostBinPath(home, name string) string {
	return filepath.Join(home, ".gbot", "bin", exeName(name, runtime.GOOS))
}

// parseProcStatusRSS reads VmRSS out of a /proc/<pid>/status payload. The
// kernel's line is "VmRSS:\t  2656 kB" — tab and padding vary, so the value is
// taken as the first field after the prefix and scaled from kB. The first
// VmRSS line decides: a malformed one is a parse failure, not a reason to
// keep scanning a status file the kernel never misformats.
func parseProcStatusRSS(data []byte) (int64, bool) {
	for line := range strings.SplitSeq(string(data), "\n") {
		if !strings.HasPrefix(line, "VmRSS:") {
			continue
		}
		fields := strings.Fields(strings.TrimPrefix(line, "VmRSS:"))
		if len(fields) < 1 {
			return 0, false
		}
		// Atoi, not ParseInt: the value is decimal and the platform int is
		// the range that matters (a resident set past it is not a number
		// this API ever reports usefully).
		n, err := strconv.Atoi(fields[0])
		if err != nil || n < 0 {
			return 0, false
		}
		return int64(n) * 1024, true
	}
	return 0, false
}

// hostBin is the goja face of host.bin(name): the absolute path of
// ~/.gbot/bin/<name>, or null when it does not exist. A wrong type or a
// non-single-segment name throws — a module resolving "a/b" has a bug its
// author should see, and a null for it would read as "not installed". os.Stat
// follows symlinks on purpose: a dev symlink (~/.gbot/bin/speech → a build
// tree) must resolve like the real file it points at.
func (r *ProtocolRunner) hostBin(call goja.FunctionCall) goja.Value {
	nameV := call.Argument(0)
	if t := jsTypeOf(nameV); t != "string" {
		panic(r.vm.NewTypeError("bin: name must be a string, got " + t))
	}
	name := nameV.String()
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
		panic(r.vm.NewTypeError("bin: name must be a single path segment, got " + strconv.Quote(name)))
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return goja.Null()
	}
	path := hostBinPath(home, name)
	if _, err := os.Stat(path); err != nil {
		return goja.Null()
	}
	return r.vm.ToValue(path)
}

// hostProcRSS is the goja face of host.procRSS(pid): the process's resident
// set in bytes, or null when there is none to report — a pid whose status
// cannot be read, or one that is readable but carries no VmRSS line (a
// kernel thread). The read is request-driven on purpose: a polling module
// would burn the loop on /proc for a number the card only shows while it is
// open.
func (r *ProtocolRunner) hostProcRSS(call goja.FunctionCall) goja.Value {
	pidV := call.Argument(0)
	if t := jsTypeOf(pidV); t != "number" {
		panic(r.vm.NewTypeError("procRSS: pid must be a positive integer, got " + t))
	}
	f := pidV.ToFloat()
	// int32 is the kernel's pid range; a number past it can only be a bug.
	if f != math.Trunc(f) || f <= 0 || f > math.MaxInt32 {
		panic(r.vm.NewTypeError("procRSS: pid must be a positive integer, got " + fmt.Sprintf("%g", f)))
	}
	rss, ok := procStatusRSS(int(f))
	if !ok {
		return goja.Null()
	}
	return r.vm.ToValue(rss)
}
