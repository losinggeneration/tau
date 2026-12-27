// Package testenv keeps test binaries away from the developer's tau install.
package testenv

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Sandbox clears every inherited TAU_* variable, points HOME, USERPROFILE,
// and the XDG config and runtime dirs into a fresh temp tree, and changes
// into an empty work directory under it. Call it from TestMain before m.Run
// and remove the returned root afterwards. The environment is not restored
// because the test binary exits after m.Run.
func Sandbox() (root string, err error) {
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(key, "TAU_") {
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			return "", fmt.Errorf("unset %s: %w", key, err)
		}
	}

	root, err = os.MkdirTemp("", "tau-test-*")
	if err != nil {
		return "", fmt.Errorf("create sandbox: %w", err)
	}
	home := filepath.Join(root, "home")
	dirs := map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_RUNTIME_DIR": filepath.Join(root, "run"),
	}
	for key, dir := range dirs {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", fmt.Errorf("create sandbox %s: %w", key, err)
		}
		if err := os.Setenv(key, dir); err != nil {
			return "", fmt.Errorf("set %s: %w", key, err)
		}
	}

	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		return "", fmt.Errorf("create sandbox work dir: %w", err)
	}
	if err := os.Chdir(work); err != nil {
		return "", fmt.Errorf("chdir sandbox work dir: %w", err)
	}
	return root, nil
}
