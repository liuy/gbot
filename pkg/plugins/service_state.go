package plugins

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/liuy/gbot/pkg/utils"
)

// serviceStateFile is the state.json a reconcile writes. KeepData and
// VolumeFrom are persisted because once the plugin directory is gone this
// file is the only thing that can say whether, and which, data to remove.
// DataDir is persisted beside the ports because the harness and the
// placeholder loader read it; teardown takes keepData from the spec the
// Manager already holds. PID and StartedAt are the registration witness: a
// freshly booted Manager finds them, checks the process still lives, and
// manages it in place instead of spawning a second one against the same
// port.
type serviceStateFile struct {
	HostPort   int    `json:"hostPort"`
	ProxyPort  int    `json:"proxyPort"`
	DataDir    string `json:"dataDir,omitempty"`
	Image      string `json:"image,omitempty"`
	KeepData   bool   `json:"keepData"`
	VolumeFrom string `json:"volumeFrom,omitempty"`
	PID        int    `json:"pid,omitempty"`
	StartedAt  int64  `json:"startedAt,omitempty"` // unix seconds
	UpdatedAt  string `json:"updatedAt"`
}

func serviceStatePath(dataDir string) string {
	return filepath.Join(dataDir, "state.json")
}

func readServiceState(dataDir string) (serviceStateFile, error) {
	return readServiceStateFile(serviceStatePath(dataDir))
}

func readServiceStateFile(path string) (serviceStateFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return serviceStateFile{}, fmt.Errorf("plugins: read service state: %w", err)
	}
	var st serviceStateFile
	if err := json.Unmarshal(data, &st); err != nil {
		return serviceStateFile{}, fmt.Errorf("plugins: parse service state: %w", err)
	}
	return st, nil
}

// writeServiceState rewrites state.json only when a persisted field changed,
// so an idempotent reconcile leaves the file byte-identical (the timestamp
// would otherwise differ on every pass).
func writeServiceState(dataDir string, st serviceStateFile) error {
	path := serviceStatePath(dataDir)
	if prev, err := readServiceStateFile(path); err == nil {
		st.UpdatedAt = prev.UpdatedAt
		if st == prev {
			return nil
		}
	}
	st.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	data, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("plugins: encode service state: %w", err)
	}
	return utils.AtomicWriteFile(path, data, 0o600)
}

// dropForeignVolumeFrom clears VolumeFrom when it lexically sits outside
// dataDir: state.json can carry a path written under a different HOME (the
// drain goroutine races the caller's HOME, and a test cleanup restoring HOME
// once sent a TempDir path into the production state.json). The field only
// feeds teardown's removeVolume, which refuses such paths anyway; dropping it
// here warns at the corruption site and the next ready reconcile writes the
// local path back. Lexical on purpose: a same-root symlink is not a foreign
// HOME artifact and stays with removeVolume's resolve-time guard.
func dropForeignVolumeFrom(plugin, dataDir string, st serviceStateFile) serviceStateFile {
	if st.VolumeFrom == "" || cleanWithin(dataDir, st.VolumeFrom) {
		return st
	}
	slog.Warn("plugins: state volumeFrom outside the plugin data dir, dropping it",
		"plugin", plugin, "path", st.VolumeFrom)
	st.VolumeFrom = ""
	return st
}
