//go:build windows

package uia

import "os"

func osExec() (string, error) { return os.Executable() }
func osTempDir() string       { return os.TempDir() }
func readDirNames(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names, nil
}
