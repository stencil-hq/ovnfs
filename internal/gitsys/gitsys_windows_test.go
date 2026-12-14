package gitsys

import (
	"os"
	"path/filepath"
	"testing"
)

func TestConfigFileFollowsGitLayouts(t *testing.T) {
	root := t.TempDir()
	install := filepath.Join(root, "Git")
	scoop := filepath.Join(root, "scoop", "apps", "git", "current")
	shims := filepath.Join(root, "scoop", "shims")
	for name, tc := range map[string]struct{ bin, shim, etc string }{
		"cmd launcher":   {bin: filepath.Join(install, "cmd"), etc: filepath.Join(install, "etc")},
		"bin launcher":   {bin: filepath.Join(install, "bin"), etc: filepath.Join(install, "etc")},
		"mingw64 binary": {bin: filepath.Join(install, "mingw64", "bin"), etc: filepath.Join(install, "etc")},
		"exec path":      {bin: filepath.Join(install, "clangarm64", "libexec", "git-core"), etc: filepath.Join(install, "etc")},
		"msys2 usr":      {bin: filepath.Join(root, "msys64", "usr", "bin"), etc: filepath.Join(root, "msys64", "etc")},
		"scoop shim":     {bin: shims, shim: "# scoop\npath = \"" + filepath.Join(scoop, "cmd", "git.exe") + "\"\nargs = \n", etc: filepath.Join(scoop, "etc")},
		"unknown layout": {bin: filepath.Join(root, "portable"), etc: ""},
	} {
		t.Run(name, func(t *testing.T) {
			if err := os.MkdirAll(tc.bin, 0o755); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(tc.bin, "git.exe")
			if err := os.WriteFile(exe, nil, 0o755); err != nil {
				t.Fatal(err)
			}
			defer os.Remove(exe)
			if tc.shim != "" {
				shim := filepath.Join(tc.bin, "git.shim")
				if err := os.WriteFile(shim, []byte(tc.shim), 0o644); err != nil {
					t.Fatal(err)
				}
				defer os.Remove(shim)
			}
			// Earlier entries without git.exe are passed over.
			path := filepath.Join(root, "empty") + string(filepath.ListSeparator) + tc.bin
			env := func(k string) (string, bool) { return path, k == "PATH" }
			want := ""
			if tc.etc != "" {
				want = filepath.Join(tc.etc, "gitconfig")
			}
			if got := ConfigFile(env); got != want {
				t.Fatalf("ConfigFile = %q, want %q", got, want)
			}
		})
	}
}

func TestConfigFileSkipsRelativePathEntries(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "cmd")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "git.exe"), nil, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(filepath.Dir(dir))
	env := func(k string) (string, bool) { return "cmd", k == "PATH" }
	if got := ConfigFile(env); got != "" {
		t.Fatalf("ConfigFile with only a relative PATH entry = %q, want none", got)
	}
}
