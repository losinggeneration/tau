package plugins

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/losinggeneration/tau/piext"
)

// checkShim fails a manifest that runs through pi-ext-shim when the shim isn't
// set up for this tau binary. Setup happens at install time, never at load.
func (m *Manager) checkShim(manifest *Manifest) error {
	if !manifestNeedsManagedShim(manifest) || piext.IsShimCurrent(m.ShimDir()) {
		return nil
	}
	return errors.New("pi-ext-shim is missing or out of date for this tau version; run `tau install --reconfigure`")
}

// NeedsShim reports whether any prepared candidate runs through pi-ext-shim.
func (p *PreparedReload) NeedsShim() (bool, error) {
	for _, path := range p.candidates.manifestPaths {
		manifest, err := p.candidates.packageManifest(path)
		if err != nil {
			return false, fmt.Errorf("read plugin manifest %s: %w", path, err)
		}
		if manifestNeedsManagedShim(manifest) {
			return true, nil
		}
	}
	return false, nil
}

// ShimDir is where pi extensions expect the pi-ext-shim runtime.
func (m *Manager) ShimDir() string {
	return filepath.Join(m.configDir, "pi-ext-shim")
}

func manifestNeedsManagedShim(manifest *Manifest) bool {
	if manifest == nil || !manifest.HasRunCommand() {
		return false
	}
	fields := manifest.Run.args
	if fields == nil {
		fields = splitCommand(manifest.Run.Command)
	}
	if len(fields) < 2 {
		return false
	}
	return strings.HasSuffix(filepath.ToSlash(fields[1]), "/pi-ext-shim/index.js")
}
