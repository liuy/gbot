package plugins

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/liuy/gbot/pkg/utils"
)

// serviceStateFile is the state.json a reconcile writes. KeepData and
// VolumeFrom are persisted because once the plugin directory is gone this
// file is the only thing that can say whether, and which, data to remove.
type serviceStateFile struct {
	HostPort   int    `json:"hostPort"`
	ProxyPort  int    `json:"proxyPort"`
	Image      string `json:"image"`
	KeepData   bool   `json:"keepData"`
	VolumeFrom string `json:"volumeFrom"`
	UpdatedAt  string `json:"updatedAt"`
}

func serviceStatePath(plugin, id string) string {
	return filepath.Join(PluginDataDir(plugin), "services", id, "state.json")
}

func readServiceState(plugin, id string) (serviceStateFile, error) {
	return readServiceStateFile(serviceStatePath(plugin, id))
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
func writeServiceState(plugin, id string, st serviceStateFile) error {
	path := serviceStatePath(plugin, id)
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
