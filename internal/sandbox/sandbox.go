// Package sandbox runs tau's agent processes through a replaceable launcher
// script that confines them to the paths they need.
package sandbox

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

//go:embed tau-sandbox.default.sh
var defaultScript []byte

// Env marks a process that already runs inside the sandbox.
const Env = "TAU_SANDBOXED"

// ProjectEnv tells the launcher which project directory tau is working in.
const ProjectEnv = "TAU_SANDBOX_PROJECT"

// MainProjectEnv names the main work tree, or bare repository, of a linked
// worktree, so the launcher can apply that project's binds too.
const MainProjectEnv = "TAU_SANDBOX_MAIN_PROJECT"

// QuietEnv, when not empty, asks the default launcher to skip bind-list
// entries without warning about them. The launcher doesn't pass it on.
const QuietEnv = "TAU_SANDBOX_QUIET"

const (
	defaultName  = "tau-sandbox.default.sh"
	overrideName = "tau-sandbox.sh"
	commonName   = "common"
)

// defaultCommon seeds the shared bind list on first use. It belongs to the
// user afterwards, so it is never rewritten.
const defaultCommon = `# Extra binds for every tau sandbox, one "PATH [ro|rw]" per line.
# See tau-sandbox.default.sh in this directory for the format.
~/.gitconfig ro
`

const projectHeader = `# Extra binds for tau sandboxes in %s, one "PATH [ro|rw]" per line.
# See tau-sandbox.default.sh in the parent directory for the format.
`

// Mounts are the paths tau itself needs inside the sandbox.
type Mounts struct {
	ReadOnly  []string
	ReadWrite []string
}

// Dir holds the launcher scripts and the user's bind lists. Only the launch
// step reads it, so it stays outside the sandbox and an agent can't loosen
// its own policy.
func Dir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve sandbox directory: %w", err)
	}
	return filepath.Join(base, "tau-sandbox"), nil
}

// Launcher returns the launcher command: the user's override script in dir,
// otherwise the built-in default script, which is rewritten whenever it
// differs from the copy embedded in tau.
func Launcher(dir string) ([]string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create sandbox directory: %w", err)
	}
	if _, err := CreateBinds(dir, ""); err != nil {
		return nil, err
	}
	override := filepath.Join(dir, overrideName)
	if _, err := os.Stat(override); err == nil {
		return []string{override}, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("inspect sandbox override: %w", err)
	}
	path := filepath.Join(dir, defaultName)
	if err := writeDefault(path); err != nil {
		return nil, fmt.Errorf("write default sandbox launcher: %w", err)
	}
	return []string{path}, nil
}

// ProjectKey names a project directory's files in the policy directory, the
// way the default launcher expects: the path without its leading "/", with
// every other "/" replaced by "-".
func ProjectKey(project string) string {
	return strings.ReplaceAll(strings.TrimPrefix(project, "/"), "/", "-")
}

// BindsFile returns the bind list for a project directory, or the list every
// project shares when project is empty. A project's file is named by
// ProjectKey.
func BindsFile(dir, project string) string {
	if project == "" {
		return filepath.Join(dir, commonName)
	}
	return filepath.Join(dir, "projects", ProjectKey(project))
}

// CreateBinds creates BindsFile(dir, project) with a short header unless it
// already exists, and returns its path. An existing file belongs to the user
// and is never rewritten.
func CreateBinds(dir, project string) (path string, err error) {
	path = BindsFile(dir, project)
	content := defaultCommon
	if project != "" {
		content = fmt.Sprintf(projectHeader, project)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create sandbox directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("create sandbox binds: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	if _, err := file.WriteString(content); err != nil {
		return "", fmt.Errorf("write sandbox binds: %w", err)
	}
	return path, nil
}

func writeDefault(path string) (err error) {
	if current, err := os.ReadFile(path); err == nil && bytes.Equal(current, defaultScript) {
		return nil
	}
	file, err := os.CreateTemp(filepath.Dir(path), "."+defaultName+"-*")
	if err != nil {
		return err
	}
	temporary := file.Name()
	defer func() {
		if removeErr := os.Remove(temporary); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			err = errors.Join(err, removeErr)
		}
	}()
	if _, err := file.Write(defaultScript); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Chmod(0o700); err != nil {
		return errors.Join(err, file.Close())
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(temporary, path)
}

// Command returns the argv that runs target through launcher with mounts.
// Mounts are sorted by path, so a parent always comes before anything nested
// in it and launchers can bind them in order.
func Command(launcher []string, mounts Mounts, target []string) []string {
	type mount struct{ flag, path string }
	all := make([]mount, 0, len(mounts.ReadOnly)+len(mounts.ReadWrite))
	for _, path := range mounts.ReadOnly {
		all = append(all, mount{"--ro", path})
	}
	for _, path := range mounts.ReadWrite {
		all = append(all, mount{"--rw", path})
	}
	slices.SortStableFunc(all, func(a, b mount) int { return strings.Compare(a.path, b.path) })
	argv := slices.Clone(launcher)
	for _, m := range all {
		argv = append(argv, m.flag, m.path)
	}
	argv = append(argv, "--")
	return append(argv, target...)
}
