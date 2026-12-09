package plugins

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/piext"
)

func writeCurrentShim(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, piext.WriteShimFilesystem(dir))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "node_modules", "jiti"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "node_modules", "jiti", "package.json"), []byte(`{"name":"jiti"}`), 0o600))
}

func TestCheckShim(t *testing.T) {
	shimManifest := func(configDir string) *Manifest {
		return &Manifest{Run: &RunSection{Command: "node " + filepath.Join(configDir, "pi-ext-shim", "index.js") + " extension.js"}}
	}
	for _, tc := range []struct {
		name     string
		manifest func(configDir string) *Manifest
		shim     bool
		wantErr  bool
	}{
		{name: "manifest without shim", manifest: func(string) *Manifest { return &Manifest{Run: &RunSection{Command: "node main.js"}} }},
		{name: "nil manifest", manifest: func(string) *Manifest { return nil }},
		{name: "missing shim", manifest: shimManifest, wantErr: true},
		{name: "current shim", manifest: shimManifest, shim: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir := t.TempDir()
			mgr := NewManager(configDir, nil, nil)
			if tc.shim {
				writeCurrentShim(t, mgr.ShimDir())
			}
			err := mgr.checkShim(tc.manifest(configDir))
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, "tau install --reconfigure")
			require.NoDirExists(t, mgr.ShimDir(), "checking must not set the shim up")
		})
	}
}

func TestPreparedReloadNeedsShim(t *testing.T) {
	for _, tc := range []struct {
		name    string
		command func(cfg string) string
		want    bool
	}{
		{name: "pi extension", command: func(cfg string) string {
			return "node " + filepath.Join(cfg, "pi-ext-shim", "index.js") + " extension.js"
		}, want: true},
		{name: "native plugin", command: func(string) string { return "node main.js" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			cfg := t.TempDir()
			root := filepath.Join(cfg, "packages", "plugin")
			require.NoError(t, os.MkdirAll(root, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "extension.js"), []byte("extension"), 0o600))
			manifest := "[plugin]\napi_version='1'\n[run]\ncommand='" + tc.command(cfg) + "'\n"
			require.NoError(t, os.WriteFile(filepath.Join(root, "tau-package.toml"), []byte(manifest), 0o600))
			prepared, err := NewManager(cfg, nil, nil).PrepareReload(t.Context(), &ai.Settings{})
			require.NoError(t, err)
			got, err := prepared.NeedsShim()
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}
