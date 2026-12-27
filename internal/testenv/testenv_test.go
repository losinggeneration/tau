package testenv

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSandboxIsolatesTauEnvironment(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(wd); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("TAU_CONFIG_DIR", "/real/config")
	t.Setenv("TAU_SKILLS_DIR", "/real/skills")
	t.Setenv("HOME", "/real/home")
	t.Setenv("USERPROFILE", "/real/home")
	t.Setenv("XDG_CONFIG_HOME", "/real/xdg")
	t.Setenv("XDG_RUNTIME_DIR", "/real/run")

	root, err := Sandbox()
	if err != nil {
		t.Fatalf("Sandbox: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Error(err)
		}
	})

	for _, key := range []string{"TAU_CONFIG_DIR", "TAU_SKILLS_DIR"} {
		if v, ok := os.LookupEnv(key); ok {
			t.Errorf("%s = %q, want unset", key, v)
		}
	}
	home := filepath.Join(root, "home")
	for key, want := range map[string]string{
		"HOME":            home,
		"USERPROFILE":     home,
		"XDG_CONFIG_HOME": filepath.Join(home, ".config"),
		"XDG_RUNTIME_DIR": filepath.Join(root, "run"),
	} {
		got := os.Getenv(key)
		if got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
		if info, err := os.Stat(got); err != nil || !info.IsDir() {
			t.Errorf("%s dir %q missing: %v", key, got, err)
		}
	}
	got, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(root, "work"); got != want {
		t.Errorf("cwd = %q, want %q", got, want)
	}
}
