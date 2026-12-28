package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
)

const (
	syncConfigDirName  = "sync"
	maxSyncIncludes    = 256
	maxSyncExtraRoots  = 15
	maxSyncConfigBytes = 64 << 10

	grantsDirName       = "mirrors"
	maxGrantsBytes      = 64 << 10
	grantsProjectPrefix = "project "
)

const syncConfigHeader = `# What tau node sync sends for %s from this machine.
# include PATH  also send PATH, which git ignores, relative to the project.
# root PATH     also sync PATH, another checkout this project builds against;
#               an absolute path or one starting with ~/.
`

// syncConfig is a project's sync configuration on this machine.
type syncConfig struct {
	// Include lists ignored paths to send, relative to the project.
	Include []string
	// Roots lists other checkouts to sync with the project, as absolute
	// paths.
	Roots []string
}

// syncConfigError is a sync configuration that can't be read or used.
type syncConfigError struct{ err error }

func (e *syncConfigError) Error() string { return e.err.Error() }

func (e *syncConfigError) Unwrap() error { return e.err }

// syncConfigPath returns the sync configuration of project. It sits in the
// policy directory, which nothing in a sandbox can write, so neither an agent
// nor the project itself can supply it.
func syncConfigPath(policyDir, project string) string {
	return filepath.Join(policyDir, syncConfigDirName, projectFileName(project))
}

// projectFileName names project's sync configuration and grants: its
// sandbox.ProjectKey, which two paths can share (/a/b-c and /a-b/c), then
// the first 8 hex digits of the SHA-256 of the cleaned path, which tell them
// apart.
func projectFileName(project string) string {
	project = filepath.Clean(project)
	sum := sha256.Sum256([]byte(project))
	return sandbox.ProjectKey(project) + "." + hex.EncodeToString(sum[:4])
}

// readSyncConfig returns project's sync configuration. A missing file or
// directory is an empty configuration. home expands root paths starting with
// ~/.
func readSyncConfig(policyDir, project, home string) (syncConfig, error) {
	for _, dir := range []string{policyDir, filepath.Join(policyDir, syncConfigDirName)} {
		exists, err := checkPrivateDir(dir, "sync configuration directory")
		if err != nil || !exists {
			return syncConfig{}, err
		}
	}
	path := syncConfigPath(policyDir, project)
	data, info, err := readPrivateFile(path, "sync configuration", maxSyncConfigBytes)
	if err != nil || info == nil {
		return syncConfig{}, err
	}
	return parseSyncConfig(data, path, project, home)
}

// parseSyncConfig parses the configuration file at path for project. Each
// line is blank, a comment starting with #, "include PATH" or "root PATH".
// Duplicates are dropped.
func parseSyncConfig(data []byte, path, project, home string) (syncConfig, error) {
	var cfg syncConfig
	if !utf8.Valid(data) {
		return cfg, fmt.Errorf("%s isn't valid UTF-8", path)
	}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		directive, value := line, ""
		if end := strings.IndexFunc(line, unicode.IsSpace); end >= 0 {
			directive, value = line[:end], strings.TrimSpace(line[end:])
		}
		where := fmt.Sprintf("%s:%d", path, i+1)
		switch directive {
		case "include", "root":
		default:
			return syncConfig{}, fmt.Errorf("%s: unknown directive %q; use include PATH or root PATH", where, directive)
		}
		if value == "" {
			return syncConfig{}, fmt.Errorf("%s: %s needs a path", where, directive)
		}
		if directive == "include" {
			if err := validateSyncInclude(value); err != nil {
				return syncConfig{}, fmt.Errorf("%s: %w", where, err)
			}
			if !slices.Contains(cfg.Include, value) {
				cfg.Include = append(cfg.Include, value)
			}
			continue
		}
		root, err := syncRoot(value, project, home)
		if err != nil {
			return syncConfig{}, fmt.Errorf("%s: %w", where, err)
		}
		if !slices.Contains(cfg.Roots, root) {
			cfg.Roots = append(cfg.Roots, root)
		}
	}
	if len(cfg.Include) > maxSyncIncludes {
		return syncConfig{}, fmt.Errorf("%s lists more than %d included paths", path, maxSyncIncludes)
	}
	if len(cfg.Roots) > maxSyncExtraRoots {
		return syncConfig{}, fmt.Errorf("%s lists more than %d roots", path, maxSyncExtraRoots)
	}
	return cfg, nil
}

func validateSyncInclude(p string) error {
	switch {
	case filepath.IsAbs(p):
		return fmt.Errorf("included path %q must be relative to the project", p)
	case !filepath.IsLocal(p) || filepath.Clean(p) != p || p == ".":
		return fmt.Errorf("included path %q must be a clean path inside the project", p)
	}
	for part := range strings.SplitSeq(p, string(filepath.Separator)) {
		if strings.EqualFold(part, ".git") {
			return fmt.Errorf("included path %q is .git or inside it", p)
		}
	}
	return nil
}

// syncRoot expands a leading ~/ in p and checks that the result can be
// synced alongside project.
func syncRoot(p, project, home string) (string, error) {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home == "" {
			return "", fmt.Errorf("root %q starts with ~/ but the home directory is unknown", p)
		}
		// Joining by hand keeps an unclean rest visible to the check below.
		p = filepath.Clean(home) + string(filepath.Separator) + rest
	}
	switch {
	case !filepath.IsAbs(p):
		return "", fmt.Errorf("root %q must be an absolute path or start with ~/", p)
	case filepath.Clean(p) != p:
		return "", fmt.Errorf("root %q must be a clean path", p)
	case p == project:
		return "", fmt.Errorf("root %s is the project itself", p)
	case within(p, project):
		return "", fmt.Errorf("root %s is inside the project", p)
	case within(project, p):
		return "", fmt.Errorf("root %s contains the project", p)
	}
	return p, nil
}

// createSyncConfig creates project's sync configuration with a commented
// header unless it exists, and returns its path.
func createSyncConfig(policyDir, project string) (path string, err error) {
	dir := filepath.Join(policyDir, syncConfigDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create sync configuration directory: %w", err)
	}
	for _, d := range []string{policyDir, dir} {
		if _, err := checkPrivateDir(d, "sync configuration directory"); err != nil {
			return "", err
		}
	}
	path = syncConfigPath(policyDir, project)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if errors.Is(err, os.ErrExist) {
		return path, nil
	}
	if err != nil {
		return "", fmt.Errorf("create sync configuration: %w", err)
	}
	defer func() {
		if closeErr := file.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close sync configuration: %w", closeErr))
		}
	}()
	if _, err := fmt.Fprintf(file, syncConfigHeader, project); err != nil {
		return "", fmt.Errorf("write sync configuration: %w", err)
	}
	return path, nil
}

// runNodeConfig handles `tau node config`: it shows a project's sync
// configuration and, with --edit, creates and edits it.
func runNodeConfig(ctx context.Context, cmd *cli.Command) error {
	if cmd.Args().Present() {
		return cli.Exit("usage: tau node config [--project <dir>] [--edit]", ExitUserError)
	}
	policyDir, err := sandbox.Dir()
	if err != nil {
		return cli.Exit(err.Error(), ExitSubsystemError)
	}
	tree, err := sandboxProject(cmd.String("project"))
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return cli.Exit(fmt.Sprintf("resolve home directory: %v", err), ExitSubsystemError)
	}
	if !cmd.Bool("edit") {
		return describeSyncConfig(cmd.Root().Writer, policyDir, tree.root, home)
	}
	path, err := createSyncConfig(policyDir, tree.root)
	if err != nil {
		return cli.Exit(err.Error(), ExitSubsystemError)
	}
	if err := editFile(ctx, path); err != nil {
		return err
	}
	if _, err := readSyncConfig(policyDir, tree.root, home); err != nil {
		return cli.Exit(fmt.Sprintf("%v\nFix it with: tau node config --edit", err), ExitUserError)
	}
	return nil
}

func describeSyncConfig(w io.Writer, policyDir, project, home string) error {
	writeLine(w, "Sync configuration for %s:\n", project)
	writeLine(w, "  %s\n", bindsState(syncConfigPath(policyDir, project)))
	cfg, err := readSyncConfig(policyDir, project, home)
	if err != nil {
		return cli.Exit(err.Error(), ExitUserError)
	}
	for _, list := range []struct {
		title   string
		entries []string
	}{{"Included paths", cfg.Include}, {"Roots", cfg.Roots}} {
		if len(list.entries) == 0 {
			writeLine(w, "%s: none\n", list.title)
			continue
		}
		writeLine(w, "%s:\n", list.title)
		for _, entry := range list.entries {
			writeLine(w, "  %s\n", entry)
		}
	}
	writeLine(w, "\n")
	writeLine(w, "\"include PATH\" also sends PATH, which git ignores, relative to the project.\n")
	writeLine(w, "\"root PATH\" also syncs PATH, another checkout the project builds against.\n")
	writeLine(w, "Run with --edit to create and edit it.\n")
	return nil
}

// grantsPath lists the extra roots that programs sandboxed for project may
// read. The file's first line names the project it belongs to, in case a
// short hash ever lets two projects share a path.
func grantsPath(policyDir, project string) string {
	return filepath.Join(policyDir, grantsDirName, projectFileName(project))
}

// writeGrants records that programs sandboxed for project may read roots,
// replacing any earlier list. An empty list removes it unless it belongs to
// another project.
func writeGrants(policyDir, project string, roots []string) error {
	if sandbox.ProjectKey(project) == "" || !grantablePath(project) {
		return fmt.Errorf("can't grant access for project %q; it must be an absolute, clean path on one line", project)
	}
	if len(roots) > maxSyncExtraRoots {
		return fmt.Errorf("at most %d extra roots can be granted", maxSyncExtraRoots)
	}
	for _, root := range roots {
		if !grantablePath(root) {
			return fmt.Errorf("granted root %q must be an absolute, clean path on one line", root)
		}
	}
	path := grantsPath(policyDir, project)
	dir := filepath.Join(policyDir, grantsDirName)
	if len(roots) == 0 {
		for _, d := range []string{policyDir, dir} {
			exists, err := checkPrivateDir(d, "sandbox grants directory")
			if err != nil || !exists {
				return err
			}
		}
		// Only a list that names another project is kept. One that can't be
		// read as a list grants nothing, so it's removed too.
		if data, info, err := readPrivateFile(path, "sandbox grants", maxGrantsBytes); err == nil && info != nil {
			if owner, _, err := parseGrants(data, path); err == nil && owner != project {
				return nil
			}
		}
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("remove sandbox grants: %w", err)
		}
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create sandbox grants directory: %w", err)
	}
	for _, d := range []string{policyDir, dir} {
		if _, err := checkPrivateDir(d, "sandbox grants directory"); err != nil {
			return err
		}
	}
	content := grantsProjectPrefix + project + "\n" + strings.Join(roots, "\n") + "\n"
	if err := writeFileAtomic(path, []byte(content)); err != nil {
		return fmt.Errorf("save sandbox grants: %w", err)
	}
	return nil
}

// readGrants returns the extra roots that programs sandboxed for project may
// read. A missing list, or one that names another project, grants nothing.
func readGrants(policyDir, project string) ([]string, error) {
	if sandbox.ProjectKey(project) == "" {
		return nil, nil
	}
	path := grantsPath(policyDir, project)
	// A missing file can't grant anything, so skipping the directory checks
	// is safe, and a machine that never received a sync launches as before.
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	for _, dir := range []string{policyDir, filepath.Join(policyDir, grantsDirName)} {
		exists, err := checkPrivateDir(dir, "sandbox grants directory")
		if err != nil || !exists {
			return nil, err
		}
	}
	data, info, err := readPrivateFile(path, "sandbox grants", maxGrantsBytes)
	if err != nil || info == nil {
		return nil, err
	}
	owner, roots, err := parseGrants(data, path)
	if err != nil {
		return nil, err
	}
	if owner != project {
		return nil, nil
	}
	for _, root := range roots {
		if !cleanAbsPath(root) {
			return nil, fmt.Errorf("sandbox grants %s: %q isn't an absolute, clean path", path, root)
		}
	}
	if len(roots) > maxSyncExtraRoots {
		return nil, fmt.Errorf("sandbox grants %s lists more than %d roots", path, maxSyncExtraRoots)
	}
	return roots, nil
}

// parseGrants splits the grants file at path into the project its first line
// names, "project PATH", and the roots on the lines after it. The roots
// aren't checked.
func parseGrants(data []byte, path string) (string, []string, error) {
	first, rest, _ := strings.Cut(string(data), "\n")
	project, ok := strings.CutPrefix(first, grantsProjectPrefix)
	if !ok || project == "" {
		return "", nil, fmt.Errorf("sandbox grants %s doesn't start with a \"project PATH\" line", path)
	}
	var roots []string
	for line := range strings.SplitSeq(rest, "\n") {
		if line != "" {
			roots = append(roots, line)
		}
	}
	return project, roots, nil
}

func cleanAbsPath(p string) bool {
	return filepath.IsAbs(p) && filepath.Clean(p) == p
}

// grantablePath reports whether p can be written to a grants file: an
// absolute, clean path that fits on one line.
func grantablePath(p string) bool {
	return cleanAbsPath(p) && !strings.Contains(p, "\n")
}
