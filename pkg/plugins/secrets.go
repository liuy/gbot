package plugins

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/liuy/gbot/pkg/utils"
)

func secretPath(plugin, name string) string {
	return filepath.Join(PluginDataDir(plugin), "secrets", name)
}

// readSecret returns the secret file's content. false for a missing file, an
// empty value, or any quote/control character: the value lands in a
// single-quoted compose.env line, where one `'` closes the literal and lets
// the rest of the value inject another line.
func readSecret(plugin, name string) (string, bool) {
	data, err := os.ReadFile(secretPath(plugin, name))
	if err != nil {
		return "", false
	}
	value := strings.TrimSpace(string(data))
	return value, validSecret(value)
}

func validSecret(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r == '\'' || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func newSecretValue() string {
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	return base64.StdEncoding.EncodeToString(buf)
}

// generateSecret creates path holding a fresh random value. O_EXCL so two
// reconciles racing on first install never overwrite each other: the loser
// reads back the winner's file. The parent directory must exist.
func generateSecret(path string) (string, error) {
	value := newSecretValue()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if !os.IsExist(err) {
			return "", fmt.Errorf("plugins: create %s: %w", path, err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("plugins: read %s: %w", path, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	_, writeErr := f.WriteString(value)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return "", fmt.Errorf("plugins: write %s: %w", path, err)
	}
	return value, nil
}

// ensureSecrets materializes every secret the manifest references before the
// first reconcile needs them: missing or blank files get a
// generated value, a user file with a quote or control character is an error
// and is left untouched. The secrets directory must already exist.
func ensureSecrets(plugin string, refs []string) error {
	for _, name := range refs {
		path := secretPath(plugin, name)
		data, err := os.ReadFile(path)
		switch {
		case os.IsNotExist(err):
			_, err = generateSecret(path)
		case err != nil:
			err = fmt.Errorf("plugins: read %s: %w", path, err)
		default:
			value := strings.TrimSpace(string(data))
			switch {
			case value == "":
				err = utils.AtomicWriteFile(path, []byte(newSecretValue()), 0o600)
			case !validSecret(value):
				err = fmt.Errorf("plugins: secret %s: must be a single line without quotes", name)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
