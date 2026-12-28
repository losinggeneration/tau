package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/internal/sandbox"
)

const (
	testSyncProject = "/home/u/app"
	testSyncHome    = "/home/u"
	testSyncPath    = "/policy/sync/home-u-app"
)

// syncPolicyDir returns a policy directory with a sync directory the
// configuration checks accept.
func syncPolicyDir(t *testing.T) string {
	t.Helper()
	dir := nodePolicyDir(t)
	require.NoError(t, os.Mkdir(filepath.Join(dir, syncConfigDirName), 0o700))
	return dir
}

func writeSyncConfig(t *testing.T, policyDir, project, content string) string {
	t.Helper()
	path := syncConfigPath(policyDir, project)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	return path
}

func TestParseSyncConfig(t *testing.T) {
	data := "# Build inputs git ignores.\n" +
		"\n" +
		"include .env\n" +
		"  include   build/my output  \n" +
		"root ~/src/lib\n" +
		"root\t/opt/shared tools\n" +
		"include .env\n" +
		"root /opt/shared tools\n"
	cfg, err := parseSyncConfig([]byte(data), testSyncPath, testSyncProject, testSyncHome)
	require.NoError(t, err)
	assert.Equal(t, []string{".env", "build/my output"}, cfg.Include)
	assert.Equal(t, []string{"/home/u/src/lib", "/opt/shared tools"}, cfg.Roots)

	empty, err := parseSyncConfig([]byte("# nothing yet\n\n"), testSyncPath, testSyncProject, testSyncHome)
	require.NoError(t, err)
	assert.Equal(t, syncConfig{}, empty)

	for _, tc := range []struct {
		name, data string
		want       []string
	}{
		{name: "unknown directive", data: "include .env\nexclude x\n", want: []string{testSyncPath + ":2:", `"exclude"`}},
		{name: "directive without a path", data: "# c\n\ninclude\n", want: []string{testSyncPath + ":3:", "include needs a path"}},
		{name: "root without a path", data: "root   \n", want: []string{testSyncPath + ":1:", "root needs a path"}},
		{name: "invalid UTF-8", data: "include \xff\n", want: []string{testSyncPath, "UTF-8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSyncConfig([]byte(tc.data), testSyncPath, testSyncProject, testSyncHome)
			require.Error(t, err)
			for _, want := range tc.want {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

func TestParseSyncConfigValidation(t *testing.T) {
	var manyIncludes, manyRoots strings.Builder
	for i := range maxSyncIncludes + 1 {
		fmt.Fprintf(&manyIncludes, "include gen/%d\n", i)
	}
	for i := range maxSyncExtraRoots + 1 {
		fmt.Fprintf(&manyRoots, "root /srv/lib%d\n", i)
	}
	for _, tc := range []struct {
		name, data, want string
	}{
		{name: "absolute included path", data: "include /etc/passwd", want: "relative to the project"},
		{name: "included path leaving the project", data: "include ../secrets", want: "clean path inside the project"},
		{name: "unclean included path", data: "include a/../b", want: "clean path inside the project"},
		{name: "the project itself", data: "include .", want: "clean path inside the project"},
		{name: ".git", data: "include .git", want: ".git or inside it"},
		{name: "inside .git", data: "include .git/hooks", want: ".git or inside it"},
		{name: "relative root", data: "root src/lib", want: "absolute path or start with ~/"},
		{name: "unclean root", data: "root /srv/a/../b", want: "clean path"},
		{name: "unclean root after expansion", data: "root ~/a/../b", want: "clean path"},
		{name: "project as its own root", data: "root " + testSyncProject, want: "project itself"},
		{name: "root inside the project", data: "root " + testSyncProject + "/vendor/lib", want: "inside the project"},
		{name: "bare ~/", data: "root ~/", want: "clean path"},
		{name: "root containing the project", data: "root /home/u", want: "contains the project"},
		{name: "too many included paths", data: manyIncludes.String(), want: fmt.Sprintf("more than %d included paths", maxSyncIncludes)},
		{name: "too many roots", data: manyRoots.String(), want: fmt.Sprintf("more than %d roots", maxSyncExtraRoots)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseSyncConfig([]byte(tc.data), testSyncPath, testSyncProject, testSyncHome)
			require.ErrorContains(t, err, tc.want)
			assert.Contains(t, err.Error(), testSyncPath)
		})
	}

	var atLimit strings.Builder
	for i := range maxSyncIncludes {
		fmt.Fprintf(&atLimit, "include gen/%d\ninclude gen/%d\n", i, i)
	}
	cfg, err := parseSyncConfig([]byte(atLimit.String()), testSyncPath, testSyncProject, testSyncHome)
	require.NoError(t, err, "duplicates must not count toward the limit")
	assert.Len(t, cfg.Include, maxSyncIncludes)

	_, err = parseSyncConfig([]byte("root ~/lib"), testSyncPath, testSyncProject, "")
	require.ErrorContains(t, err, "home directory is unknown")
}

func TestReadSyncConfig(t *testing.T) {
	project := filepath.Join(t.TempDir(), "app")

	t.Run("missing directory", func(t *testing.T) {
		cfg, err := readSyncConfig(nodePolicyDir(t), project, testSyncHome)
		require.NoError(t, err)
		assert.Equal(t, syncConfig{}, cfg)
	})
	t.Run("missing policy directory", func(t *testing.T) {
		cfg, err := readSyncConfig(filepath.Join(t.TempDir(), "absent"), project, testSyncHome)
		require.NoError(t, err)
		assert.Equal(t, syncConfig{}, cfg)
	})
	t.Run("missing file", func(t *testing.T) {
		cfg, err := readSyncConfig(syncPolicyDir(t), project, testSyncHome)
		require.NoError(t, err)
		assert.Equal(t, syncConfig{}, cfg)
	})
	t.Run("valid file", func(t *testing.T) {
		policy := syncPolicyDir(t)
		writeSyncConfig(t, policy, project, "include .env\nroot /srv/lib\n")
		cfg, err := readSyncConfig(policy, project, testSyncHome)
		require.NoError(t, err)
		assert.Equal(t, syncConfig{Include: []string{".env"}, Roots: []string{"/srv/lib"}}, cfg)
	})
	t.Run("oversized file", func(t *testing.T) {
		policy := syncPolicyDir(t)
		writeSyncConfig(t, policy, project, "#"+strings.Repeat("x", maxSyncConfigBytes)+"\n")
		_, err := readSyncConfig(policy, project, testSyncHome)
		require.ErrorContains(t, err, "larger than")
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, policy string)
		want  string
	}{
		{name: "group-writable file", setup: func(t *testing.T, policy string) {
			path := writeSyncConfig(t, policy, project, "include .env\n")
			require.NoError(t, os.Chmod(path, 0o620))
		}, want: "must not be able to write"},
		{name: "symlinked file", setup: func(t *testing.T, policy string) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			require.NoError(t, os.WriteFile(target, []byte("include .env\n"), 0o600))
			require.NoError(t, os.Symlink(target, syncConfigPath(policy, project)))
		}, want: "symbolic link"},
		{name: "group-writable sync directory", setup: func(t *testing.T, policy string) {
			writeSyncConfig(t, policy, project, "include .env\n")
			require.NoError(t, os.Chmod(filepath.Join(policy, syncConfigDirName), 0o770))
		}, want: "must not be able to write"},
		{name: "symlinked sync directory", setup: func(t *testing.T, policy string) {
			sync := filepath.Join(policy, syncConfigDirName)
			require.NoError(t, os.Remove(sync))
			target := filepath.Join(t.TempDir(), "real")
			require.NoError(t, os.Mkdir(target, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(target, projectFileName(project)), []byte("include .env\n"), 0o600))
			require.NoError(t, os.Symlink(target, sync))
		}, want: "symbolic link"},
		{name: "group-writable policy directory", setup: func(t *testing.T, policy string) {
			writeSyncConfig(t, policy, project, "include .env\n")
			require.NoError(t, os.Chmod(policy, 0o770))
		}, want: "must not be able to write"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := syncPolicyDir(t)
			tc.setup(t, policy)
			_, err := readSyncConfig(policy, project, testSyncHome)
			require.ErrorContains(t, err, tc.want)
		})
	}
}

func TestSyncConfigPathBesideBindList(t *testing.T) {
	policy := "/home/u/.config/tau-sandbox"
	for _, project := range []string{"/home/u/src/app", "/srv/my project"} {
		path := syncConfigPath(policy, project)
		binds := sandbox.BindsFile(policy, project)
		assert.Regexp(t, "^"+regexp.QuoteMeta(filepath.Base(binds))+`\.[0-9a-f]{8}$`, filepath.Base(path),
			"the sync configuration isn't named like the bind list plus a hash")
		assert.Equal(t, filepath.Dir(filepath.Dir(binds)), filepath.Dir(filepath.Dir(path)), "the sync configuration isn't beside the bind list")
		assert.Equal(t, filepath.Join(policy, "sync", projectFileName(project)), path)
		assert.Equal(t, filepath.Join(policy, "mirrors", projectFileName(project)), grantsPath(policy, project))
	}
	assert.Equal(t, projectFileName("/home/u/src/app"), projectFileName("/home/u/src/app/"), "an unclean path got another name")
}

func TestProjectFilesOfPathsWithOneKey(t *testing.T) {
	policy := syncPolicyDir(t)
	nested, flat := "/a/b-c", "/a-b/c"
	require.Equal(t, sandbox.ProjectKey(nested), sandbox.ProjectKey(flat))
	assert.NotEqual(t, syncConfigPath(policy, nested), syncConfigPath(policy, flat), "the projects share a sync configuration")
	assert.NotEqual(t, grantsPath(policy, nested), grantsPath(policy, flat), "the projects share a grants file")

	writeSyncConfig(t, policy, nested, "include .env\nroot /srv/lib\n")
	cfg, err := readSyncConfig(policy, flat, testSyncHome)
	require.NoError(t, err)
	assert.Equal(t, syncConfig{}, cfg, "a project got the configuration of another with the same key")
	cfg, err = readSyncConfig(policy, nested, testSyncHome)
	require.NoError(t, err)
	assert.Equal(t, syncConfig{Include: []string{".env"}, Roots: []string{"/srv/lib"}}, cfg)

	require.NoError(t, writeGrants(policy, nested, []string{"/srv/lib"}))
	roots, err := readGrants(policy, flat)
	require.NoError(t, err)
	assert.Empty(t, roots, "a project got the roots granted to another with the same key")
	require.NoError(t, writeGrants(policy, flat, nil))
	roots, err = readGrants(policy, nested)
	require.NoError(t, err)
	assert.Equal(t, []string{"/srv/lib"}, roots, "removing one project's grants removed another's")
}

func TestCreateSyncConfig(t *testing.T) {
	policy := filepath.Join(t.TempDir(), "tau-sandbox")
	project := "/home/u/src/app"
	path, err := createSyncConfig(policy, project)
	require.NoError(t, err)
	assert.Equal(t, syncConfigPath(policy, project), path)

	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(data), "# What tau node sync sends for "+project), "got %q", data)
	assert.Contains(t, string(data), "include PATH")
	assert.Contains(t, string(data), "root PATH")
	for _, p := range []string{path, filepath.Dir(path), policy} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		want := os.FileMode(0o700)
		if p == path {
			want = 0o600
		}
		assert.Equal(t, want, info.Mode().Perm(), "mode of %s", p)
	}
	cfg, err := readSyncConfig(policy, project, testSyncHome)
	require.NoError(t, err, "the header must parse")
	assert.Equal(t, syncConfig{}, cfg)

	require.NoError(t, os.WriteFile(path, []byte("include .env\n"), 0o600))
	again, err := createSyncConfig(policy, project)
	require.NoError(t, err)
	assert.Equal(t, path, again)
	data, err = os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "include .env\n", string(data), "an existing configuration was rewritten")
}

func runNodeConfigCommand(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out strings.Builder
	cmd := newRootCommand()
	cmd.Writer = &out
	cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
	err := cmd.Run(t.Context(), append([]string{"tau", "node", "config"}, args...))
	return out.String(), err
}

func TestNodeConfigCommand(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	policy, err := sandbox.Dir()
	require.NoError(t, err)
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "sub"), 0o700))

	out, err := runNodeConfigCommand(t, "--project", filepath.Join(project, "sub"))
	require.NoError(t, err)
	assert.Contains(t, out, "Sync configuration for "+project+":")
	assert.Contains(t, out, syncConfigPath(policy, project)+" (not created yet)")
	assert.Contains(t, out, "Included paths: none")
	assert.Contains(t, out, "Roots: none")
	assert.Contains(t, out, `"include PATH"`)
	assert.Contains(t, out, `"root PATH"`)
	_, err = os.Stat(policy)
	assert.ErrorIs(t, err, os.ErrNotExist, "showing the configuration must not create it")

	require.NoError(t, os.MkdirAll(filepath.Join(policy, syncConfigDirName), 0o700))
	require.NoError(t, os.Chmod(policy, 0o700))
	writeSyncConfig(t, policy, project, "include .env\nroot /opt/shared lib\n")
	out, err = runNodeConfigCommand(t, "--project", project)
	require.NoError(t, err)
	assert.Contains(t, out, syncConfigPath(policy, project)+"\n")
	assert.Contains(t, out, "Included paths:\n  .env\n")
	assert.Contains(t, out, "Roots:\n  /opt/shared lib\n")

	writeSyncConfig(t, policy, project, "include /etc/passwd\n")
	_, err = runNodeConfigCommand(t, "--project", project)
	require.Error(t, err)
	assert.Equal(t, ExitUserError, nodeExitCode(t, err))
	assert.Contains(t, err.Error(), "relative to the project")

	_, err = runNodeConfigCommand(t, "extra")
	assert.Equal(t, ExitUserError, nodeExitCode(t, err))
	_, err = runNodeConfigCommand(t, "--project", filepath.Join(project, "missing"))
	assert.Equal(t, ExitUserError, nodeExitCode(t, err))
}

func TestGrants(t *testing.T) {
	policy := nodePolicyDir(t)
	project := "/work/app"
	path := grantsPath(policy, project)
	assert.Equal(t, filepath.Join(policy, grantsDirName, projectFileName(project)), path)

	roots, err := readGrants(policy, project)
	require.NoError(t, err)
	assert.Empty(t, roots, "a missing list grants nothing")

	require.NoError(t, writeGrants(policy, project, []string{"/work/lib", "/work/other tools"}))
	roots, err = readGrants(policy, project)
	require.NoError(t, err)
	assert.Equal(t, []string{"/work/lib", "/work/other tools"}, roots)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "project /work/app\n/work/lib\n/work/other tools\n", string(data))
	info, err := os.Stat(path)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	info, err = os.Stat(filepath.Dir(path))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o700), info.Mode().Perm())

	require.NoError(t, writeGrants(policy, project, []string{"/work/lib"}))
	roots, err = readGrants(policy, project)
	require.NoError(t, err)
	assert.Equal(t, []string{"/work/lib"}, roots)
	entries, err := os.ReadDir(filepath.Dir(path))
	require.NoError(t, err)
	assert.Len(t, entries, 1, "a temporary file was left behind")

	other, err := readGrants(policy, "/work/other")
	require.NoError(t, err)
	assert.Empty(t, other, "another project inherited the grants")

	require.NoError(t, writeGrants(policy, project, nil))
	assert.NoFileExists(t, path)
	require.NoError(t, writeGrants(policy, project, nil), "removing a missing list must succeed")
	require.NoError(t, writeGrants(filepath.Join(t.TempDir(), "absent"), project, nil))

	require.ErrorContains(t, writeGrants(policy, project, []string{"relative"}), "absolute, clean path")
	require.ErrorContains(t, writeGrants(policy, project, []string{"/a/../b"}), "absolute, clean path")
	require.ErrorContains(t, writeGrants(policy, project, make([]string, maxSyncExtraRoots+1)), "at most")
	require.ErrorContains(t, writeGrants(policy, project, []string{"/work/lib\n/etc"}), "one line")
	require.ErrorContains(t, writeGrants(policy, "/work/app\n/etc", []string{"/work/lib"}), "one line")
	require.ErrorContains(t, writeGrants(policy, "work/app", []string{"/work/lib"}), "absolute, clean path")
	require.ErrorContains(t, writeGrants(policy, "/work/../app", []string{"/work/lib"}), "absolute, clean path")
}

func TestGrantsNameTheirProject(t *testing.T) {
	policy := nodePolicyDir(t)
	project := "/a/b"
	limit := make([]string, maxSyncExtraRoots)
	for i := range limit {
		limit[i] = fmt.Sprintf("/lib/%d", i)
	}
	require.NoError(t, writeGrants(policy, project, limit))
	roots, err := readGrants(policy, project)
	require.NoError(t, err)
	assert.Equal(t, limit, roots, "the project line counted as a root")

	// A list at the project's path that names another project.
	path := grantsPath(policy, project)
	require.NoError(t, os.WriteFile(path, []byte("project /a-b\n/lib/other\n"), 0o600))
	roots, err = readGrants(policy, project)
	require.NoError(t, err)
	assert.Empty(t, roots, "a project got the roots of the project the list names")
	require.NoError(t, writeGrants(policy, project, nil))
	assert.FileExists(t, path, "removing one project's list removed another's")

	require.NoError(t, writeGrants(policy, project, []string{"/lib/one"}))
	roots, err = readGrants(policy, project)
	require.NoError(t, err)
	assert.Equal(t, []string{"/lib/one"}, roots)

	require.NoError(t, writeGrants(policy, project, nil))
	assert.NoFileExists(t, path)

	require.NoError(t, os.WriteFile(path, []byte("/lib/one\n"), 0o600))
	_, err = readGrants(policy, project)
	require.ErrorContains(t, err, path)
	require.ErrorContains(t, err, "project PATH")
	require.NoError(t, writeGrants(policy, project, nil))
	assert.NoFileExists(t, path, "a list without a project line was kept")
}

func TestReadGrantsWithoutFile(t *testing.T) {
	project := "/work/app"
	symlinked := func(t *testing.T) (string, string) {
		t.Helper()
		target := nodePolicyDir(t)
		link := filepath.Join(t.TempDir(), "policy")
		require.NoError(t, os.Symlink(target, link))
		return link, target
	}

	t.Run("symlinked policy directory", func(t *testing.T) {
		link, target := symlinked(t)
		roots, err := readGrants(link, project)
		require.NoError(t, err)
		assert.Empty(t, roots)

		require.NoError(t, writeGrants(target, "/work/other", []string{"/work/lib"}))
		roots, err = readGrants(link, project)
		require.NoError(t, err)
		assert.Empty(t, roots)
	})

	t.Run("group-writable policy directory", func(t *testing.T) {
		policy := nodePolicyDir(t)
		require.NoError(t, writeGrants(policy, "/work/other", []string{"/work/lib"}))
		require.NoError(t, os.Chmod(policy, 0o770))
		roots, err := readGrants(policy, project)
		require.NoError(t, err)
		assert.Empty(t, roots)

		_, err = readGrants(policy, "/work/other")
		require.ErrorContains(t, err, "must not be able to write", "a present list skipped the directory checks")
	})

	t.Run("symlinked policy directory with a list", func(t *testing.T) {
		link, target := symlinked(t)
		require.NoError(t, writeGrants(target, project, []string{"/work/lib"}))
		_, err := readGrants(link, project)
		require.ErrorContains(t, err, "symbolic link")
	})
}

func TestGrantsRefuseUnsafeFiles(t *testing.T) {
	project := "/work/app"
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, policy string)
		want  string
	}{
		{name: "group-writable file", setup: func(t *testing.T, policy string) {
			require.NoError(t, writeGrants(policy, project, []string{"/work/lib"}))
			require.NoError(t, os.Chmod(grantsPath(policy, project), 0o620))
		}, want: "must not be able to write"},
		{name: "symlinked file", setup: func(t *testing.T, policy string) {
			require.NoError(t, os.Mkdir(filepath.Join(policy, grantsDirName), 0o700))
			target := filepath.Join(t.TempDir(), "elsewhere")
			require.NoError(t, os.WriteFile(target, []byte("/\n"), 0o600))
			require.NoError(t, os.Symlink(target, grantsPath(policy, project)))
		}, want: "symbolic link"},
		{name: "group-writable directory", setup: func(t *testing.T, policy string) {
			require.NoError(t, writeGrants(policy, project, []string{"/work/lib"}))
			require.NoError(t, os.Chmod(filepath.Join(policy, grantsDirName), 0o770))
		}, want: "must not be able to write"},
		{name: "relative entry", setup: func(t *testing.T, policy string) {
			require.NoError(t, writeGrants(policy, project, []string{"/work/lib"}))
			require.NoError(t, os.WriteFile(grantsPath(policy, project), []byte("project /work/app\nwork/lib\n"), 0o600))
		}, want: "absolute, clean path"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := nodePolicyDir(t)
			tc.setup(t, policy)
			_, err := readGrants(policy, project)
			require.ErrorContains(t, err, tc.want)
		})
	}
}
