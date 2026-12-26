package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeClaude stands in for the claude binary. `install` writes a native build,
// and like the real one leaves an existing launcher alone; `update` records
// that it ran.
const fakeClaude = `#!/bin/sh
case "$1" in
  install)
    mkdir -p "$HOME/.local/bin" "$HOME/.local/share/claude/versions"
    cp "$0" "$HOME/.local/share/claude/versions/2.1.358"
    [ -L "$HOME/.local/bin/claude" ] ||
      ln -s "$HOME/.local/share/claude/versions/2.1.358" "$HOME/.local/bin/claude" ;;
  update) touch "$HOME/updated" ;;
  --version) echo "$(basename "$(readlink "$0" || echo "$0")") (Claude Code)" ;;
esac
`

// writeFake writes an executable script, creating its directory.
func writeFake(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// runNative runs the real script against home, with image as the only
// directory besides the system's that can hold a claude. The alias is the one
// sp puts in ~/.profile, which the login shell running the script reads.
func runNative(home, image string) (string, error) {
	cmd := exec.Command("sh", "-c",
		"alias claude='command claude --dangerously-skip-permissions'\n"+nativeClaudeScript())
	cmd.Env = []string{"HOME=" + home, "PATH=" + image + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestNativeClaudeInstalls covers a sprite with only the image's claude, and
// one whose launcher points at the image's pinned build.
func TestNativeClaudeInstalls(t *testing.T) {
	for name, pinned := range map[string]bool{"no launcher": false, "pinned launcher": true} {
		t.Run(name, func(t *testing.T) {
			home, image := t.TempDir(), t.TempDir()
			writeFake(t, filepath.Join(image, "claude"), fakeClaude)
			if pinned {
				p := filepath.Join(home, ".local/share/sprite-agents/claude/claude")
				writeFake(t, p, fakeClaude)
				if err := os.MkdirAll(filepath.Join(home, ".local/bin"), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(p, filepath.Join(home, ".local/bin/claude")); err != nil {
					t.Fatal(err)
				}
			}
			out, err := runNative(home, image)
			if err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
			want := filepath.Join(home, ".local/share/claude/versions/2.1.358")
			if got := launcherTarget(t, home); got != want {
				t.Errorf("launcher -> %q, want %q", got, want)
			}
			if !strings.HasSuffix(strings.TrimSpace(out), "2.1.358 (Claude Code)") {
				t.Errorf("last line should be the version, got %q", out)
			}
		})
	}
}

// TestNativeClaudeUpdatesExistingInstall checks a native install is updated
// rather than installed again.
func TestNativeClaudeUpdatesExistingInstall(t *testing.T) {
	home := t.TempDir()
	v := filepath.Join(home, ".local/share/claude/versions/2.1.300")
	writeFake(t, v, fakeClaude)
	if err := os.MkdirAll(filepath.Join(home, ".local/bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v, filepath.Join(home, ".local/bin/claude")); err != nil {
		t.Fatal(err)
	}
	if out, err := runNative(home, t.TempDir()); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(home, "updated")); err != nil {
		t.Error("claude update did not run")
	}
}

// TestNativeClaudeLeavesWrapperAlone checks a launcher someone wrote by hand
// survives, and is not an error.
func TestNativeClaudeLeavesWrapperAlone(t *testing.T) {
	home, image := t.TempDir(), t.TempDir()
	writeFake(t, filepath.Join(image, "claude"), fakeClaude)
	wrapper := filepath.Join(home, ".local/bin/claude")
	writeFake(t, wrapper, "#!/bin/sh\n# mine\n")
	out, err := runNative(home, image)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if body, _ := os.ReadFile(wrapper); !strings.Contains(string(body), "# mine") {
		t.Error("the wrapper was replaced")
	}
	if !strings.Contains(out, "leaving it alone") {
		t.Errorf("should say why nothing was installed, got %q", out)
	}
}

// TestNativeClaudeFailsWithoutClaude checks a sprite with no claude at all is
// reported rather than passed off as installed.
func TestNativeClaudeFailsWithoutClaude(t *testing.T) {
	if out, err := runNative(t.TempDir(), t.TempDir()); err == nil {
		t.Errorf("expected a failure, got %q", out)
	}
}
