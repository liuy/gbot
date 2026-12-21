package plugins

import (
	"path/filepath"
	"testing"
)

// hostBinPath composes home/.gbot/bin/<name>: the same place binDir() puts
// managed binaries, with the platform's exe name via exeName (whose GOOS
// variants are covered by service_binary_test.go's exeName table — only the
// join is asserted here).
func TestHostBinPathJoin(t *testing.T) {
	for _, tc := range []struct{ home, name, want string }{
		{"/home/u", "speech", "/home/u/.gbot/bin/speech"},
		{"/home/u", "open-connector", "/home/u/.gbot/bin/open-connector"},
		{"", "speech", ".gbot/bin/speech"},
	} {
		got := hostBinPath(tc.home, tc.name)
		if got != tc.want {
			t.Errorf("hostBinPath(%q, %q) = %q, want %q", tc.home, tc.name, got, tc.want)
		}
	}
	if filepath.IsAbs(hostBinPath("/home/u", "speech")) != true {
		t.Error("an absolute home must yield an absolute bin path")
	}
}

// parseProcStatusRSS on real /proc shapes: the value is the first field after
// VmRSS: and the unit is kB whatever padding the kernel used.
func TestParseProcStatusRSS(t *testing.T) {
	for _, tc := range []struct {
		name string
		data string
		want int64
		ok   bool
	}{
		{"real shape", "Name:\tspeech\nVmRSS:\t  2656 kB\nThreads:\t6\n", 2656 * 1024, true},
		{"single space", "VmRSS: 1024 kB\n", 1024 * 1024, true},
		{"zero is a value", "VmRSS:\t  0 kB\n", 0, true},
		{"first line wins", "VmRSS: 100 kB\nVmRSS: 200 kB\n", 100 * 1024, true},
		{"other lines ignored", "Name:\tspeech\nThreads:\t6\n", 0, false},
		{"no vmrss at all", "", 0, false},
		{"non-numeric value", "VmRSS:\t  abc kB\n", 0, false},
		{"value only, no unit", "VmRSS:\t  512\n", 512 * 1024, true},
		{"bare prefix", "VmRSS:\n", 0, false},
		{"negative value", "VmRSS:\t  -1 kB\n", 0, false},
	} {
		got, ok := parseProcStatusRSS([]byte(tc.data))
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseProcStatusRSS(%q) = (%d, %v), want (%d, %v)", tc.data, got, ok, tc.want, tc.ok)
		}
	}
}
