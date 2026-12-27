package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/internal/testenv"
)

func TestMain(m *testing.M) {
	root, err := testenv.Sandbox()
	if err != nil {
		fmt.Fprintf(os.Stderr, "sandbox cli tests: %v\n", err)
		os.Exit(1)
	}

	configDir := filepath.Join(root, "config")
	sessionsDir := filepath.Join(root, "sessions")
	for _, dir := range []string{configDir, sessionsDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "create cli test dir %s: %v\n", dir, err)
			os.Exit(1)
		}
	}
	for key, value := range map[string]string{
		"TAU_CONFIG_DIR":  configDir,
		"TAU_SESSION_DIR": sessionsDir,
		// Root-command tests would otherwise replace the test binary with
		// the sandbox launcher.
		sandbox.Env: "1",
	} {
		if err := os.Setenv(key, value); err != nil {
			fmt.Fprintf(os.Stderr, "set %s: %v\n", key, err)
			os.Exit(1)
		}
	}

	code := m.Run()

	if err := os.RemoveAll(root); err != nil {
		fmt.Fprintf(os.Stderr, "remove cli test sandbox: %v\n", err)
		code = 1
	}
	os.Exit(code)
}
