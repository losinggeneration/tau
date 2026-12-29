package cli

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v3"

	"github.com/losinggeneration/tau/ai"
	"github.com/losinggeneration/tau/internal/sandbox"
	"github.com/losinggeneration/tau/rpc/coord"
)

func TestProjectRoot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		setup       func(t *testing.T, base string) (cwd string)
		wantRoot    string
		wantMain    string
		wantGitDirs []string
	}{
		{name: "outside a repository", setup: func(t *testing.T, base string) string { return base }, wantRoot: "."},
		{name: "repository subdirectory", setup: func(t *testing.T, base string) string {
			require.NoError(t, os.MkdirAll(filepath.Join(base, ".git"), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Join(base, "sub", "dir"), 0o700))
			return filepath.Join(base, "sub", "dir")
		}, wantRoot: ".", wantGitDirs: []string{".git"}},
		{name: "linked worktree", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "main", ".git", "worktrees", "wt")
			require.NoError(t, os.MkdirAll(gitDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Join(base, "wt"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(base, "wt", ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
			return filepath.Join(base, "wt")
		}, wantRoot: "wt", wantMain: "main", wantGitDirs: []string{filepath.Join("main", ".git", "worktrees", "wt"), filepath.Join("main", ".git")}},
		{name: "worktree of a bare repository", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, "app.git", "worktrees", "wt")
			require.NoError(t, os.MkdirAll(gitDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600))
			require.NoError(t, os.MkdirAll(filepath.Join(base, "wt"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(base, "wt", ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
			return filepath.Join(base, "wt")
		}, wantRoot: "wt", wantMain: "app.git", wantGitDirs: []string{filepath.Join("app.git", "worktrees", "wt"), "app.git"}},
		{name: "submodule has no main work tree", setup: func(t *testing.T, base string) string {
			gitDir := filepath.Join(base, ".git", "modules", "sub")
			require.NoError(t, os.MkdirAll(gitDir, 0o700))
			require.NoError(t, os.MkdirAll(filepath.Join(base, "sub"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(base, "sub", ".git"), []byte("gitdir: ../.git/modules/sub\n"), 0o600))
			return filepath.Join(base, "sub")
		}, wantRoot: "sub", wantGitDirs: []string{filepath.Join(".git", "modules", "sub")}},
		{name: "repository at home is not the project", setup: func(t *testing.T, base string) string {
			require.NoError(t, os.MkdirAll(filepath.Join(base, "home", ".git"), 0o700))
			require.NoError(t, os.MkdirAll(filepath.Join(base, "home", "notes"), 0o700))
			return filepath.Join(base, "home", "notes")
		}, wantRoot: filepath.Join("home", "notes")},
		{name: "home itself", setup: func(t *testing.T, base string) string {
			require.NoError(t, os.MkdirAll(filepath.Join(base, "home", ".git"), 0o700))
			return filepath.Join(base, "home")
		}, wantRoot: "home", wantGitDirs: []string{filepath.Join("home", ".git")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := t.TempDir()
			got, err := projectRoot(tc.setup(t, base), filepath.Join(base, "home"))
			require.NoError(t, err)
			assert.Equal(t, filepath.Join(base, tc.wantRoot), got.root)
			var wantMain string
			if tc.wantMain != "" {
				wantMain = filepath.Join(base, tc.wantMain)
			}
			assert.Equal(t, wantMain, got.main)
			var want []string
			for _, dir := range tc.wantGitDirs {
				want = append(want, filepath.Join(base, dir))
			}
			assert.Equal(t, want, got.gitDirs)
		})
	}
}

func TestSandboxMounts(t *testing.T) {
	base := t.TempDir()
	runtime := filepath.Join(base, "run")
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv("TAU_PACKAGE_DIR", "")
	t.Setenv("TAU_SKILLS_DIR", "")
	t.Setenv("TAU_PROMPTS_DIR", "")
	t.Setenv("TAU_THEMES_DIR", "")
	cfg := filepath.Join(base, "cfg")
	t.Setenv("TAU_CONFIG_DIR", cfg)
	require.NoError(t, os.MkdirAll(cfg, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cfg, "mcp.json"), []byte("{}"), 0o600))
	daemonState := []string{filepath.Join(cfg, "coordinator-abc.workers"), filepath.Join(cfg, "workers")}
	for _, dir := range daemonState {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	daemonState = append(daemonState, filepath.Join(cfg, "node-id"))
	require.NoError(t, os.WriteFile(filepath.Join(cfg, "node-id"), nil, 0o600))
	project := filepath.Join(base, "src", "app")
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".git", "hooks"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".git", "config"), nil, 0o600))
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".tau", "extensions"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(base, "src", "AGENTS.md"), []byte("ancestor"), 0o600))
	executable := filepath.Join(base, "bin", "tau")
	require.NoError(t, os.MkdirAll(filepath.Dir(executable), 0o700))
	require.NoError(t, os.WriteFile(executable, nil, 0o700))
	sessions := filepath.Join(base, "elsewhere", "sessions")
	clientSocket := filepath.Join(runtime, "tau", "tau.sock")
	workerSocket := filepath.Join(runtime, "tau", "worker", "tau.sock")

	mounts, gotProject, err := sandboxMounts(&ai.Settings{}, sandboxTarget{
		cfgDir: cfg, sessionDir: sessions, cwd: filepath.Join(project, "pkg"), home: filepath.Join(base, "home"),
		clientSocket: clientSocket, workerSocket: workerSocket, executables: []string{executable},
	})
	require.NoError(t, err)

	assert.Equal(t, project, gotProject.root)
	assert.ElementsMatch(t, []string{project, filepath.Join(project, ".git"), cfg, sessions}, mounts.ReadWrite)
	assert.Contains(t, mounts.ReadOnly, filepath.Dir(workerSocket))

	assert.Subset(t, mounts.ReadOnly, []string{
		filepath.Join(cfg, "packages"), filepath.Join(cfg, "extensions"), filepath.Join(cfg, "mcp.json"),
		filepath.Join(project, ".tau", "extensions"), filepath.Join(project, ".git", "hooks"), filepath.Join(project, ".git", "config"),
		filepath.Join(base, "src", "AGENTS.md"), executable,
	})
	assert.Subset(t, mounts.ReadOnly, daemonState, "the daemon's recovery state is writable from the sandbox")
	assert.NotContains(t, mounts.ReadOnly, filepath.Dir(executable), "the executable's whole directory is exposed")
	assert.NotContains(t, mounts.ReadOnly, filepath.Join(cfg, "SYSTEM.md"), "missing files must not be mounted")
	for _, dir := range protectedConfigDirs {
		assert.DirExists(t, filepath.Join(cfg, dir), "protected directories exist before mounting")
	}
	assert.DirExists(t, sessions)

	standalone, _, err := sandboxMounts(&ai.Settings{}, sandboxTarget{
		cfgDir: cfg, sessionDir: sessions, cwd: project, home: filepath.Join(base, "home"), clientSocket: clientSocket,
	})
	require.NoError(t, err)
	assert.NotContains(t, standalone.ReadOnly, filepath.Dir(workerSocket), "a standalone agent got the worker socket")

	exposed := filepath.Join(project, "run", "tau.sock")
	_, _, err = sandboxMounts(&ai.Settings{}, sandboxTarget{
		cfgDir: cfg, sessionDir: sessions, cwd: project, home: filepath.Join(base, "home"),
		clientSocket: exposed, workerSocket: coord.WorkerSocketPath(exposed),
	})
	require.ErrorContains(t, err, "expose the coordinator socket", "a client socket inside the project was mounted")
}

func TestSandboxMountsPolicyDir(t *testing.T) {
	t.Setenv("TAU_PACKAGE_DIR", "")
	t.Setenv("TAU_SKILLS_DIR", "")
	t.Setenv("TAU_PROMPTS_DIR", "")
	t.Setenv("TAU_THEMES_DIR", "")
	repo := func(t *testing.T, dir string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Join(dir, ".git"), 0o700))
	}
	worktree := func(t *testing.T, base string) {
		t.Helper()
		gitDir := filepath.Join(base, "main", ".git", "worktrees", "wt")
		require.NoError(t, os.MkdirAll(gitDir, 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600))
		require.NoError(t, os.MkdirAll(filepath.Join(base, "wt"), 0o700))
		require.NoError(t, os.WriteFile(filepath.Join(base, "wt", ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
	}
	// Paths in a case are relative to its base directory unless absolute.
	// With no wantReadOnly, the policy directory must not be mounted.
	for _, tc := range []struct {
		name                        string
		setup                       func(t *testing.T, base string)
		cwd, cfg, policy            string
		wantReadOnly, wantReadWrite []string
		wantErr                     string
	}{
		{
			name:  "project contains the policy directory",
			setup: func(t *testing.T, base string) { repo(t, filepath.Join(base, "dot")) },
			cwd:   "dot", policy: filepath.Join("dot", "tau-sandbox"),
			wantReadOnly: []string{filepath.Join("dot", "tau-sandbox")}, wantReadWrite: []string{"dot"},
		},
		{
			name: "project is the policy directory", setup: func(t *testing.T, base string) { repo(t, filepath.Join(base, "policy")) },
			cwd: "policy", policy: "policy", wantErr: "policy directory",
		},
		{
			name:  "project inside the policy directory",
			setup: func(t *testing.T, base string) { repo(t, filepath.Join(base, "policy", "projects", "app")) },
			cwd:   filepath.Join("policy", "projects", "app"), policy: "policy", wantErr: "policy directory",
		},
		{
			name: "config directory contains the policy directory", setup: func(t *testing.T, base string) { repo(t, filepath.Join(base, "app")) },
			cwd: "app", cfg: "xdg", policy: filepath.Join("xdg", "tau-sandbox"),
			wantReadOnly: []string{filepath.Join("xdg", "tau-sandbox")}, wantReadWrite: []string{"xdg", "app"},
		},
		{
			name: "unrelated project", setup: func(t *testing.T, base string) { repo(t, filepath.Join(base, "app")) },
			cwd: "app", policy: "policy", wantReadWrite: []string{"app"},
		},
		{
			name: "project reached through a symlink",
			setup: func(t *testing.T, base string) {
				repo(t, filepath.Join(base, "real"))
				require.NoError(t, os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "link")))
			},
			cwd: "link", policy: filepath.Join("real", "tau-sandbox"),
			wantReadOnly:  []string{filepath.Join("real", "tau-sandbox"), filepath.Join("link", "tau-sandbox")},
			wantReadWrite: []string{"link"},
		},
		{
			name: "policy directory reached through a symlinked parent",
			setup: func(t *testing.T, base string) {
				repo(t, filepath.Join(base, "dot"))
				require.NoError(t, os.MkdirAll(filepath.Join(base, "dot", "config"), 0o700))
				require.NoError(t, os.Symlink(filepath.Join(base, "dot", "config"), filepath.Join(base, "xdg")))
			},
			cwd: "dot", policy: filepath.Join("xdg", "tau-sandbox"),
			wantReadOnly:  []string{filepath.Join("xdg", "tau-sandbox"), filepath.Join("dot", "config", "tau-sandbox")},
			wantReadWrite: []string{"dot"},
		},
		{
			name: "worktree's common git directory contains the policy directory", setup: worktree,
			cwd: "wt", policy: filepath.Join("main", ".git", "tau-sandbox"),
			wantReadOnly:  []string{filepath.Join("main", ".git", "tau-sandbox")},
			wantReadWrite: []string{"wt", filepath.Join("main", ".git")},
		},
		{
			name: "worktree's git directory is the policy directory", setup: worktree,
			cwd: "wt", policy: filepath.Join("main", ".git", "worktrees", "wt"),
			wantErr: "policy directory",
		},
		{
			name: "project at the filesystem root", cwd: "/", policy: "policy",
			wantReadOnly: []string{"policy"}, wantReadWrite: []string{"/"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)
			abs := func(path string) string {
				if filepath.IsAbs(path) {
					return path
				}
				return filepath.Join(base, path)
			}
			t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
			if tc.setup != nil {
				tc.setup(t, base)
			}
			cfg := abs(cmp.Or(tc.cfg, "cfg"))
			t.Setenv("TAU_CONFIG_DIR", cfg)
			policy := abs(tc.policy)
			require.NoError(t, os.MkdirAll(cfg, 0o700))
			require.NoError(t, os.MkdirAll(abs(tc.cwd), 0o700))
			require.NoError(t, os.MkdirAll(policy, 0o700))

			mounts, _, err := sandboxMounts(&ai.Settings{}, sandboxTarget{
				cfgDir: cfg, sessionDir: filepath.Join(base, "sessions"), cwd: abs(tc.cwd), home: filepath.Join(base, "home"),
				policyDir: policy,
			})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				assert.Contains(t, err.Error(), policy)
				return
			}
			require.NoError(t, err)
			var wantReadOnly, wantReadWrite []string
			for _, path := range tc.wantReadOnly {
				wantReadOnly = append(wantReadOnly, abs(path))
			}
			for _, path := range tc.wantReadWrite {
				wantReadWrite = append(wantReadWrite, abs(path))
			}
			assert.Subset(t, mounts.ReadWrite, wantReadWrite)
			assert.NotContains(t, mounts.ReadWrite, policy, "the policy directory is writable")
			if len(wantReadOnly) == 0 {
				assert.NotContains(t, mounts.ReadOnly, policy, "the policy directory was mounted")
				return
			}
			assert.Subset(t, mounts.ReadOnly, wantReadOnly, "the policy directory isn't protected")

			argv := sandbox.Command([]string{"launcher"}, mounts, []string{"tau"})
			for _, protected := range wantReadOnly {
				ro := mountIndex(argv, "--ro", protected)
				require.GreaterOrEqual(t, ro, 0, "%s isn't bound read-only", protected)
				for _, writable := range mounts.ReadWrite {
					if within(protected, writable) {
						assert.Greater(t, ro, mountIndex(argv, "--rw", writable), "%s is bound before its parent %s", protected, writable)
					}
				}
			}
		})
	}
}

func TestSandboxMountsGrantedRoots(t *testing.T) {
	requireGit(t)
	t.Setenv("TAU_PACKAGE_DIR", "")
	t.Setenv("TAU_SKILLS_DIR", "")
	t.Setenv("TAU_PROMPTS_DIR", "")
	t.Setenv("TAU_THEMES_DIR", "")
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	cfg := filepath.Join(base, "cfg")
	policy := filepath.Join(base, "policy")
	state := filepath.Join(base, "state")
	project := filepath.Join(base, "app")
	other := filepath.Join(base, "other")
	lib := filepath.Join(base, "lib")
	plain := filepath.Join(base, "plain")
	link := filepath.Join(base, "link")
	missing := filepath.Join(base, "missing")
	nested := filepath.Join(base, "my", "app")
	flat := filepath.Join(base, "my-app")
	for _, dir := range []string{cfg, policy, filepath.Join(project, ".git"), filepath.Join(other, ".git"), filepath.Join(flat, ".git"), plain} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	syncMirror(t, state, lib)
	// A grant names a path; what is there may have changed since.
	require.NoError(t, os.Symlink(lib, link))
	require.NoError(t, writeGrants(policy, project, []string{lib, plain, link, missing}))
	require.NoError(t, writeGrants(policy, nested, []string{lib}))
	mounts := func(t *testing.T, cwd, policyDir, stateDir string) (sandbox.Mounts, error) {
		t.Helper()
		m, _, err := sandboxMounts(&ai.Settings{}, sandboxTarget{
			cfgDir: cfg, sessionDir: filepath.Join(base, "sessions"), cwd: cwd, home: filepath.Join(base, "home"),
			policyDir: policyDir, stateDir: stateDir,
		})
		return m, err
	}

	got, err := mounts(t, project, policy, state)
	require.NoError(t, err)
	assert.Contains(t, got.ReadOnly, lib, "a granted mirror isn't readable")
	assert.NotContains(t, got.ReadWrite, lib, "a granted root is writable")
	assert.NotContains(t, got.ReadOnly, plain, "a granted directory that sync doesn't manage was mounted")
	assert.NotContains(t, got.ReadOnly, link, "a granted root that is a symlink was mounted")
	assert.NotContains(t, got.ReadOnly, missing, "a granted root that doesn't exist was mounted")

	got, err = mounts(t, other, policy, state)
	require.NoError(t, err)
	assert.NotContains(t, got.ReadOnly, lib, "another project got the granted root")

	got, err = mounts(t, flat, policy, state)
	require.NoError(t, err)
	assert.NotContains(t, got.ReadOnly, lib, "a project got the roots granted to another with the same key")

	got, err = mounts(t, project, "", state)
	require.NoError(t, err)
	assert.NotContains(t, got.ReadOnly, lib, "grants were read without a policy directory")

	got, err = mounts(t, project, policy, "")
	require.NoError(t, err)
	assert.NotContains(t, got.ReadOnly, lib, "grants were mounted without a mirror state directory")

	require.NoError(t, os.Chmod(grantsPath(policy, project), 0o620))
	_, err = mounts(t, project, policy, state)
	require.ErrorContains(t, err, "must not be able to write", "an unsafe grants file was skipped instead of refused")
}

func TestNodeCommandMounts(t *testing.T) {
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	runtime := filepath.Join(base, "run")
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	cfg := filepath.Join(base, "cfg")
	t.Setenv("TAU_CONFIG_DIR", cfg)
	policy := filepath.Join(base, "policy")
	state := filepath.Join(base, "state")
	project := filepath.Join(base, "app")
	lib := filepath.Join(base, "lib")
	sessions := filepath.Join(base, "sessions")
	home := filepath.Join(base, "home")
	for _, dir := range []string{cfg, policy, filepath.Join(project, ".git", "hooks"), filepath.Join(project, ".tau", "extensions")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(cfg, "mcp.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(project, ".git", "config"), nil, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(base, "AGENTS.md"), []byte("ancestor"), 0o600))
	syncMirror(t, state, lib)
	require.NoError(t, writeGrants(policy, project, []string{lib}))
	clientSocket := filepath.Join(runtime, "tau", "tau.sock")
	workerSocket := coord.WorkerSocketPath(clientSocket)

	mounts, tree, err := nodeCommandMounts(sandboxTarget{
		cwd: project, home: home, clientSocket: clientSocket, policyDir: policy, stateDir: state,
	})
	require.NoError(t, err)
	assert.Equal(t, project, tree.root)
	assert.ElementsMatch(t, []string{project, filepath.Join(project, ".git")}, mounts.ReadWrite)
	assert.Subset(t, mounts.ReadOnly, []string{
		filepath.Join(project, ".git", "hooks"), filepath.Join(project, ".git", "config"),
		filepath.Join(project, ".tau", "extensions"), lib,
	})
	for _, absent := range []string{cfg, filepath.Join(cfg, "mcp.json"), sessions, filepath.Dir(workerSocket), filepath.Join(base, "AGENTS.md")} {
		assert.NotContains(t, mounts.ReadOnly, absent, "a remote command got %s", absent)
		assert.NotContains(t, mounts.ReadWrite, absent, "a remote command got %s", absent)
	}
	assert.NoDirExists(t, filepath.Join(cfg, "packages"), "a remote command's sandbox created Tau's directories")

	dot := filepath.Join(base, "dot")
	nested := filepath.Join(dot, "tau-sandbox")
	require.NoError(t, os.MkdirAll(filepath.Join(dot, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(nested, 0o700))
	mounts, _, err = nodeCommandMounts(sandboxTarget{cwd: dot, home: home, clientSocket: clientSocket, policyDir: nested})
	require.NoError(t, err)
	assert.Contains(t, mounts.ReadOnly, nested, "a project containing the policy directory made it writable")

	inside := filepath.Join(policy, "projects", "app")
	require.NoError(t, os.MkdirAll(filepath.Join(inside, ".git"), 0o700))
	_, _, err = nodeCommandMounts(sandboxTarget{cwd: inside, home: home, clientSocket: clientSocket, policyDir: policy})
	require.ErrorContains(t, err, "policy directory")

	exposed := filepath.Join(project, "run", "tau.sock")
	_, _, err = nodeCommandMounts(sandboxTarget{cwd: project, home: home, clientSocket: exposed})
	require.ErrorContains(t, err, "expose the coordinator socket")
}

func TestGrantedRootsThroughSymlink(t *testing.T) {
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	policy := filepath.Join(base, "policy")
	state := filepath.Join(base, "state")
	project := filepath.Join(base, "app")
	link := filepath.Join(base, "link")
	lib := filepath.Join(base, "lib")
	for _, dir := range []string{policy, project} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.Symlink(project, link))
	syncMirror(t, state, lib)
	require.NoError(t, writeGrants(policy, project, []string{lib}))

	direct, err := grantedRoots(policy, state, project)
	require.NoError(t, err)
	assert.Equal(t, []string{lib}, direct)
	linked, err := grantedRoots(policy, state, link)
	require.NoError(t, err)
	assert.Equal(t, direct, linked, "a project opened through a symlink got other roots")
}

// plantGitFile replaces the .git of dir with a file that points git at
// gitDir, as a program confined to dir could.
func plantGitFile(t *testing.T, dir, gitDir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o700))
	require.NoError(t, os.MkdirAll(gitDir, 0o700))
	require.NoError(t, os.RemoveAll(filepath.Join(dir, ".git")))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
}

func TestSyncedRoot(t *testing.T) {
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	state := filepath.Join(base, "state")
	mirror := filepath.Join(base, "mirror")
	syncMirror(t, state, mirror)
	nested := filepath.Join(mirror, "a", "b")
	beside := filepath.Join(base, "beside")
	for _, dir := range []string{nested, beside} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}

	for _, tc := range []struct {
		name, stateDir, dir, want string
	}{
		{name: "the mirror", stateDir: state, dir: mirror, want: mirror},
		{name: "a nested subdirectory", stateDir: state, dir: nested, want: mirror},
		{name: "beside a mirror", stateDir: state, dir: beside},
		{name: "the mirror's parent", stateDir: state, dir: base},
		{name: "no state directory", dir: mirror},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := syncedRoot(tc.stateDir, tc.dir)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.want != "", ok)
		})
	}
}

// testMirrorMounts makes a mirror under a state directory made for the test,
// and returns the base directory, the state directory and the mirror.
func testMirrorMounts(t *testing.T) (base, state, mirror string) {
	t.Helper()
	requireGit(t)
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	state = filepath.Join(base, "state")
	mirror = filepath.Join(base, "mirror")
	syncMirror(t, state, mirror)
	return base, state, mirror
}

func TestNodeCommandMountsIgnoreGitFileInMirror(t *testing.T) {
	base, state, mirror := testMirrorMounts(t)
	other := filepath.Join(base, "other")
	plantGitFile(t, mirror, other)

	mounts, tree, err := nodeCommandMounts(sandboxTarget{cwd: mirror, home: filepath.Join(base, "home"), stateDir: state})
	require.NoError(t, err)

	assert.Equal(t, mirror, tree.root)
	assert.Empty(t, tree.gitDirs, "a .git file in a mirror named a git directory")
	assert.Equal(t, []string{mirror}, mounts.ReadWrite)
	assert.NotContains(t, mounts.ReadOnly, other, "a .git file in a mirror chose a mount")
}

func TestNodeCommandMountsIgnoreGitFileInMirrorSubdirectory(t *testing.T) {
	base, state, mirror := testMirrorMounts(t)
	sub := filepath.Join(mirror, "sub")
	other := filepath.Join(base, "other")
	plantGitFile(t, sub, other)

	mounts, tree, err := nodeCommandMounts(sandboxTarget{cwd: sub, home: filepath.Join(base, "home"), stateDir: state})
	require.NoError(t, err)

	assert.Equal(t, mirror, tree.root, "a .git file in a subdirectory made it the project")
	assert.Equal(t, []string{filepath.Join(mirror, ".git")}, tree.gitDirs)
	assert.Equal(t, []string{mirror}, mounts.ReadWrite)
	assert.NotContains(t, mounts.ReadOnly, other, "a .git file in a mirror chose a mount")
}

func TestNodeCommandMountsSkipLinkedProtectedEntriesInMirror(t *testing.T) {
	base, state, mirror := testMirrorMounts(t)
	outside := filepath.Join(base, "outside")
	configTarget := filepath.Join(outside, "config")
	extensionsTarget := filepath.Join(outside, "extensions")
	require.NoError(t, os.MkdirAll(extensionsTarget, 0o700))
	require.NoError(t, os.WriteFile(configTarget, nil, 0o600))
	config := filepath.Join(mirror, ".git", "config")
	require.NoError(t, os.RemoveAll(config))
	require.NoError(t, os.Symlink(configTarget, config))
	extensions := filepath.Join(mirror, ".tau", "extensions")
	require.NoError(t, os.MkdirAll(filepath.Dir(extensions), 0o700))
	require.NoError(t, os.Symlink(extensionsTarget, extensions))
	hooks := filepath.Join(mirror, ".git", "hooks")
	require.NoError(t, os.MkdirAll(hooks, 0o700))

	mounts, _, err := nodeCommandMounts(sandboxTarget{cwd: mirror, home: filepath.Join(base, "home"), stateDir: state})
	require.NoError(t, err)

	for _, linked := range []string{config, configTarget, extensions, extensionsTarget} {
		assert.NotContains(t, mounts.ReadOnly, linked, "a protected entry that is a symlink was mounted")
		assert.NotContains(t, mounts.ReadWrite, linked)
	}
	assert.Contains(t, mounts.ReadOnly, hooks, "the mirror's hooks aren't protected")
	assert.Equal(t, []string{mirror}, mounts.ReadWrite)
}

func TestNodeCommandMountsProtectLinksThatStayInMirror(t *testing.T) {
	base, state, mirror := testMirrorMounts(t)
	shared := filepath.Join(mirror, "shared", "skills")
	require.NoError(t, os.MkdirAll(shared, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(mirror, ".tau"), 0o700))
	skills := filepath.Join(mirror, ".tau", "skills")
	require.NoError(t, os.Symlink(filepath.Join("..", "shared", "skills"), skills))
	// A link that only leaves the mirror on its second hop still leaves it.
	outside := filepath.Join(base, "outside")
	require.NoError(t, os.MkdirAll(outside, 0o700))
	hop := filepath.Join(mirror, "hop")
	require.NoError(t, os.Symlink(outside, hop))
	prompts := filepath.Join(mirror, ".tau", "prompts")
	require.NoError(t, os.Symlink(filepath.Join("..", "hop"), prompts))

	mounts, _, err := nodeCommandMounts(sandboxTarget{cwd: mirror, home: filepath.Join(base, "home"), stateDir: state})
	require.NoError(t, err)

	assert.Contains(t, mounts.ReadOnly, shared, "what a link inside the mirror names isn't protected")
	for _, leaked := range []string{skills, prompts, hop, outside} {
		assert.NotContains(t, mounts.ReadOnly, leaked)
	}
	assert.Equal(t, []string{mirror}, mounts.ReadWrite)
}

func TestNodeCommandMountsRefuseLinkToPathWithLineBreak(t *testing.T) {
	base, state, mirror := testMirrorMounts(t)
	// Written as a bind line, the target reads as the mirror's x followed by a
	// read-write bind of /home/someone/.ssh.
	target := filepath.Join(mirror, "x\n3\trw\t", "home", "someone", ".ssh")
	require.NoError(t, os.MkdirAll(target, 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(mirror, ".tau"), 0o700))
	require.NoError(t, os.Symlink(target, filepath.Join(mirror, ".tau", "skills")))

	_, _, err := nodeCommandMounts(sandboxTarget{cwd: mirror, home: filepath.Join(base, "home"), stateDir: state})

	require.EqualError(t, err, fmt.Sprintf("the sandbox can't mount %q: its path holds a tab or a line break", target))
}

func TestFinishMountsRefusesTabsAndLineBreaks(t *testing.T) {
	tree := workTree{root: "/work"}
	for _, c := range []string{"\t", "\n", "\r"} {
		path := "/work/a" + c + "b"
		for _, mounts := range []sandbox.Mounts{
			{ReadOnly: []string{"/work/c", path}, ReadWrite: []string{"/work"}},
			{ReadOnly: []string{"/work/c"}, ReadWrite: []string{"/work", path}},
		} {
			_, _, err := finishMounts(mounts, sandboxTarget{}, tree)
			require.EqualError(t, err, fmt.Sprintf("the sandbox can't mount %q: its path holds a tab or a line break", path), "%+v", mounts)
		}
	}

	mounts, _, err := finishMounts(sandbox.Mounts{ReadOnly: []string{"/work/a b"}, ReadWrite: []string{"/work"}}, sandboxTarget{}, tree)
	require.NoError(t, err)
	assert.Equal(t, []string{"/work/a b"}, mounts.ReadOnly)
	assert.Equal(t, []string{"/work"}, mounts.ReadWrite)
}

func TestHeldMirrorDecidesMounts(t *testing.T) {
	t.Setenv("TAU_PACKAGE_DIR", "")
	t.Setenv("TAU_SKILLS_DIR", "")
	t.Setenv("TAU_PROMPTS_DIR", "")
	t.Setenv("TAU_THEMES_DIR", "")
	base, state, mirror := testMirrorMounts(t)
	policy := filepath.Join(base, "policy")
	cfg := filepath.Join(base, "cfg")
	for _, dir := range []string{policy, cfg} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	other := filepath.Join(base, "other")
	syncMirror(t, state, other)
	lib := filepath.Join(base, "lib")
	syncMirror(t, state, lib)
	require.NoError(t, writeGrants(policy, other, []string{lib}))
	// A program in the mirror swapped a directory for a link to another mirror.
	sub := filepath.Join(mirror, "sub")
	require.NoError(t, os.Symlink(other, sub))
	home := filepath.Join(base, "home")

	for name, plan := range map[string]func(sandboxTarget) (sandbox.Mounts, workTree, error){
		"a remote command": nodeCommandMounts,
		"an agent": func(target sandboxTarget) (sandbox.Mounts, workTree, error) {
			target.cfgDir, target.sessionDir = cfg, filepath.Join(base, "sessions")
			return sandboxMounts(&ai.Settings{}, target)
		},
	} {
		t.Run(name, func(t *testing.T) {
			target := sandboxTarget{cwd: sub, home: home, policyDir: policy, stateDir: state}
			lookedUp, _, err := plan(target)
			require.NoError(t, err)
			require.Contains(t, lookedUp.ReadWrite, sub, "looked up from the path alone, the link doesn't count as a mirror")

			target.mirror = mirror
			mounts, tree, err := plan(target)
			require.NoError(t, err)
			assert.Equal(t, mirror, tree.root)
			assert.Contains(t, mounts.ReadWrite, mirror, "the held mirror isn't writable")
			for _, leaked := range []string{other, sub, lib} {
				assert.NotContains(t, mounts.ReadWrite, leaked, "a link in the held mirror mounted %s", leaked)
				assert.NotContains(t, mounts.ReadOnly, leaked, "a link in the held mirror mounted %s", leaked)
			}

			for _, outside := range []string{filepath.Join(base, "plain"), mirror + "2", other} {
				target.cwd = outside
				mounts, _, err = plan(target)
				require.ErrorContains(t, err, "isn't in "+mirror+", the synced directory held for it", outside)
				assert.Zero(t, mounts, "%s outside the held mirror mounted something", outside)
			}
		})
	}
}

func TestNodeCommandMountsFollowGitFileOutsideMirrors(t *testing.T) {
	base, state, _ := testMirrorMounts(t)
	plain := filepath.Join(base, "plain")
	other := filepath.Join(base, "other")
	plantGitFile(t, plain, other)
	sub := filepath.Join(plain, "sub")
	subGit := filepath.Join(base, "sub-git")
	plantGitFile(t, sub, subGit)
	home := filepath.Join(base, "home")

	mounts, tree, err := nodeCommandMounts(sandboxTarget{cwd: plain, home: home, stateDir: state})
	require.NoError(t, err)
	assert.Equal(t, plain, tree.root)
	assert.ElementsMatch(t, []string{plain, other}, mounts.ReadWrite, "a worktree outside mirrors lost its git directory")

	mounts, tree, err = nodeCommandMounts(sandboxTarget{cwd: sub, home: home, stateDir: state})
	require.NoError(t, err)
	assert.Equal(t, sub, tree.root)
	assert.ElementsMatch(t, []string{sub, subGit}, mounts.ReadWrite)
}

func TestSandboxMountsWithoutGrants(t *testing.T) {
	t.Setenv("TAU_PACKAGE_DIR", "")
	t.Setenv("TAU_SKILLS_DIR", "")
	t.Setenv("TAU_PROMPTS_DIR", "")
	t.Setenv("TAU_THEMES_DIR", "")
	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	cfg := filepath.Join(base, "cfg")
	policy := filepath.Join(base, "policy")
	project := filepath.Join(base, "app")
	for _, dir := range []string{cfg, policy, filepath.Join(project, ".git")} {
		require.NoError(t, os.MkdirAll(dir, 0o700))
	}
	require.NoError(t, os.Chmod(policy, 0o770))

	_, tree, err := sandboxMounts(&ai.Settings{}, sandboxTarget{
		cfgDir: cfg, sessionDir: filepath.Join(base, "sessions"), cwd: project, home: filepath.Join(base, "home"), policyDir: policy,
	})
	require.NoError(t, err, "a policy directory without grants stopped the launch")
	assert.Equal(t, project, tree.root)
}

// mountIndex returns the index of flag followed by path in argv, or -1.
func mountIndex(argv []string, flag, path string) int {
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == flag && argv[i+1] == path {
			return i
		}
	}
	return -1
}

func TestGlobalSessionDir(t *testing.T) {
	for _, tc := range []struct {
		name, env, setting, flag, want string
	}{
		{name: "default", want: "/cfg/sessions"},
		{name: "setting", setting: "/var/sessions", want: "/var/sessions"},
		{name: "environment beats setting", env: "/env/sessions", setting: "/var/sessions", want: "/env/sessions"},
		{name: "flag beats everything", env: "/env/sessions", flag: "/flag/sessions", want: "/flag/sessions"},
		{name: "relative to cwd", setting: "rel", want: "/work/rel"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TAU_SESSION_DIR", tc.env)
			assert.Equal(t, tc.want, globalSessionDir(&ai.Settings{SessionDir: tc.setting}, "/cfg", "/work", tc.flag))
		})
	}
}

func TestSandboxedCommand(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", filepath.Join(base, "run"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(base, "xdg"))
	t.Setenv("TAU_SESSION_DIR", "")
	cfg := filepath.Join(base, "cfg")
	require.NoError(t, os.MkdirAll(cfg, 0o700))
	executable := filepath.Join(base, "tau")
	require.NoError(t, os.WriteFile(executable, nil, 0o700))
	cwd := filepath.Join(base, "work")
	require.NoError(t, os.MkdirAll(filepath.Join(cwd, ".tau"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(cwd, ".tau", "settings.json"), []byte(`{"sessionDir":"/"}`), 0o600))

	argv, env, err := sandboxedCommand(cfg, "", cwd, "", "", []string{executable, "worker"})
	require.NoError(t, err)
	assert.Equal(t, []string{sandbox.Env + "=1", sandbox.ProjectEnv + "=" + cwd}, env)
	assert.Equal(t, filepath.Join(base, "xdg", "tau-sandbox", "tau-sandbox.default.sh"), argv[0])
	assert.FileExists(t, argv[0])
	assert.Equal(t, []string{"--", executable, "worker"}, argv[len(argv)-3:])
	assert.NotContains(t, argv, "/", "project settings widened the sandbox")

	gitDir := filepath.Join(cwd, ".git", "worktrees", "wt")
	require.NoError(t, os.MkdirAll(gitDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "commondir"), []byte("../..\n"), 0o600))
	worktree := filepath.Join(base, "wt")
	require.NoError(t, os.MkdirAll(worktree, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(worktree, ".git"), []byte("gitdir: "+gitDir+"\n"), 0o600))
	_, env, err = sandboxedCommand(cfg, "", worktree, "", "", []string{executable, "worker"})
	require.NoError(t, err)
	assert.Equal(t, []string{sandbox.Env + "=1", sandbox.ProjectEnv + "=" + worktree, sandbox.MainProjectEnv + "=" + cwd}, env,
		"a worktree's launcher doesn't learn its main project")

	dotfiles := filepath.Join(base, "xdg")
	require.NoError(t, os.MkdirAll(filepath.Join(dotfiles, ".git"), 0o700))
	argv, _, err = sandboxedCommand(cfg, "", dotfiles, "", "", []string{executable, "worker"})
	require.NoError(t, err)
	writable := mountIndex(argv, "--rw", dotfiles)
	require.GreaterOrEqual(t, writable, 0)
	assert.Greater(t, mountIndex(argv, "--ro", filepath.Join(dotfiles, "tau-sandbox")), writable,
		"a project containing the policy directory made it writable")
}

func TestEnterSandboxStaysPut(t *testing.T) {
	for _, tc := range []struct {
		name, env string
		args      []string
	}{
		{name: "already sandboxed", env: "1", args: []string{"tau"}},
		{name: "unsafe", args: []string{"tau", "--unsafe"}},
		{name: "launcher cleared the environment", args: []string{"tau", "--sandboxed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(sandbox.Env, tc.env)
			var ran bool
			// Parsing sets the flags it is given, so the shared RootFlags would
			// leave --sandboxed set for later tests.
			cmd := &cli.Command{Name: "tau", Flags: cloneFlags(RootFlags), Action: func(_ context.Context, cmd *cli.Command) error {
				ran = true
				return enterSandbox(cmd)
			}}
			require.NoError(t, cmd.Run(t.Context(), tc.args))
			require.True(t, ran)
		})
	}
}

func TestSandboxCommand(t *testing.T) {
	project := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(project, ".git"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(project, "sub"), 0o700))
	file := filepath.Join(project, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))
	for _, tc := range []struct {
		name    string
		args    []string
		want    []string
		wantErr string
	}{
		{name: "current project", args: []string{"sandbox"}, want: []string{"Sandbox binds for " + project, filepath.Join("projects", strings.ReplaceAll(strings.TrimPrefix(project, "/"), "/", "-")) + " (not created yet)", "--common"}},
		{name: "project flag finds the work tree", args: []string{"sandbox", "--project", filepath.Join(project, "sub")}, want: []string{"Sandbox binds for " + project + ":"}},
		{name: "common", args: []string{"sandbox", "--common"}, want: []string{"every project", filepath.Join("tau-sandbox", "common")}},
		{name: "common and project conflict", args: []string{"sandbox", "--common", "--project", project}, wantErr: "can't be combined"},
		{name: "missing project", args: []string{"sandbox", "--project", filepath.Join(project, "missing")}, wantErr: "project directory"},
		{name: "project is a file", args: []string{"sandbox", "--project", file}, wantErr: "not a directory"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			config := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", config)
			t.Chdir(filepath.Join(project, "sub"))
			var out strings.Builder
			cmd := newRootCommand()
			cmd.Writer = &out
			cmd.ExitErrHandler = func(context.Context, *cli.Command, error) {}
			err := cmd.Run(t.Context(), append([]string{"tau"}, tc.args...))
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			for _, want := range tc.want {
				assert.Contains(t, out.String(), want)
			}
			entries, err := os.ReadDir(config)
			require.NoError(t, err)
			assert.Empty(t, entries, "showing a bind list must not create it")
		})
	}
}
