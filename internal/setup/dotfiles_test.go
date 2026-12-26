package setup

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sh runs a shell script with HOME set and returns its output, failing the test
// if it exits non-zero.
func sh(t *testing.T, home, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home, "GH_TOKEN=",
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	return string(out)
}

// dotfilesFixture creates an origin repo with a zshrc and a skill, whose install
// links both and counts its runs. It returns a sprite home, the origin path and
// the config pointing at it.
func dotfilesFixture(t *testing.T) (home, origin string, conf *DotfilesConf) {
	t.Helper()
	home, origin = t.TempDir(), t.TempDir()
	sh(t, home, `cd `+shellQuote(origin)+` && git init -q -b main && mkdir skills &&
		echo '. ~/.zshrc.local' > zshrc && echo one > skills/a && git add . && git commit -qm one`)
	return home, origin, &DotfilesConf{
		Repo: origin,
		Path: ".dotfiles",
		Install: `echo run >> ~/installs; mkdir -p ~/.claude; ln -sfn ~/.dotfiles/zshrc ~/.zshrc;
			ln -sfn ~/.dotfiles/skills ~/.claude/skills`,
	}
}

// read returns a file's contents, or "" if it doesn't exist.
func read(path ...string) string {
	b, _ := os.ReadFile(filepath.Join(path...))
	return string(b)
}

func TestDotfilesInstallOnceThenUpdate(t *testing.T) {
	home, origin, conf := dotfilesFixture(t)

	r := parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if len(r.Warnings) != 0 {
		t.Fatalf("warnings on first run: %q", r.Warnings)
	}
	for _, p := range []string{".zshrc", ".claude/skills", ".claude/skills/a"} {
		if !r.Linked.Has(p) {
			t.Errorf("%s not reported as linked: %q", p, r.Linked)
		}
	}
	for _, p := range []string{".claude/settings.json", ".zshrc.local", ".claude"} {
		if r.Linked.Has(p) {
			t.Errorf("%s wrongly reported as linked", p)
		}
	}

	sh(t, home, `cd `+shellQuote(origin)+` && echo two > skills/a && git commit -qam two`)
	r = parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if len(r.Warnings) != 0 {
		t.Errorf("warnings on update: %q", r.Warnings)
	}
	if got := read(home, ".claude/skills/a"); got != "two\n" {
		t.Errorf("skill not updated: %q", got)
	}
	if got := read(home, "installs"); got != "run\n" {
		t.Errorf("install should run once, ran: %q", got)
	}
}

func TestDotfilesFailedInstallRetries(t *testing.T) {
	home, _, conf := dotfilesFixture(t)
	good := conf.Install
	conf.Install = "echo broken; exit 1"
	r := parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if len(r.Warnings) != 1 || !strings.Contains(r.Warnings[0], "broken") {
		t.Fatalf("want one install warning, got %q", r.Warnings)
	}
	conf.Install = good
	r = parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if len(r.Warnings) != 0 || !r.Linked.Has(".zshrc") {
		t.Errorf("install not retried: %+v", r)
	}
}

func TestDotfilesKeepsLocalWork(t *testing.T) {
	home, origin, conf := dotfilesFixture(t)
	sh(t, home, dotfilesScript(conf))

	// An uncommitted edit in the way of the update.
	sh(t, home, `echo mine > ~/.dotfiles/skills/a; cd `+shellQuote(origin)+` && echo two > skills/a && git commit -qam two`)
	r := parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if got := read(home, ".claude/skills/a"); got != "mine\n" {
		t.Errorf("uncommitted edit lost: %q", got)
	}
	if w := strings.Join(r.Warnings, "\n"); !strings.Contains(w, "not updated") || !strings.Contains(w, "uncommitted") {
		t.Errorf("warnings = %q", r.Warnings)
	}

	// The same edit committed: the branches have diverged.
	sh(t, home, `cd ~/.dotfiles && git commit -qam mine`)
	r = parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if got := read(home, ".claude/skills/a"); got != "mine\n" {
		t.Errorf("local commit lost: %q", got)
	}
	if w := strings.Join(r.Warnings, "\n"); !strings.Contains(w, "not updated") || !strings.Contains(w, "aren't pushed") {
		t.Errorf("warnings = %q", r.Warnings)
	}
	if !r.Linked.Has(".zshrc") {
		t.Error("links must still be reported when the update fails")
	}
}

func TestDotfilesLeavesOtherDirectoryAlone(t *testing.T) {
	home, _, conf := dotfilesFixture(t)
	sh(t, home, `mkdir ~/.dotfiles && echo x > ~/.dotfiles/mine`)
	r := parseDotfilesOutput(sh(t, home, dotfilesScript(conf)))
	if len(r.Warnings) != 1 || read(home, ".dotfiles/mine") != "x\n" || read(home, "installs") != "" {
		t.Errorf("result %+v, installs %q", r, read(home, "installs"))
	}
}

func TestRcFile(t *testing.T) {
	home := t.TempDir()
	sh(t, home, `mkdir ~/d ~/.ssh; echo '. ~/.zshrc.local' > ~/d/z; echo hi > ~/d/b
		echo 'Include ~/.ssh/config.local' > ~/d/c; echo '. ~/.profile.local' > ~/.profile
		ln -s ~/d/z ~/.zshrc; ln -s ~/d/b ~/.bashrc; ln -s ~/d/c ~/.ssh/config`)
	for in, want := range map[string]string{
		".zshrc":      ".zshrc.local",      // link that reads its .local
		".ssh/config": ".ssh/config.local", // the same below a directory
		".bashrc":     ".bashrc",           // link that doesn't
		".profile":    ".profile",          // real file
		".missing":    ".missing",
	} {
		got := strings.TrimSpace(sh(t, home, rcFileScript+"rc_file "+in))
		if got != filepath.Join(home, want) {
			t.Errorf("rc_file %s = %s, want ~/%s", in, got, want)
		}
	}
}

func TestParseDotfilesSection(t *testing.T) {
	parse := func(body string) (*SetupConf, error) {
		p := filepath.Join(t.TempDir(), "setup.conf")
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return ParseSetupConf(p)
	}

	conf, err := parse("[dotfiles]\nrepo = me/dots\ninstall = A=1 script/install --x\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := *conf.Dotfiles; got != (DotfilesConf{Repo: "me/dots", Path: ".dotfiles", Install: "A=1 script/install --x"}) {
		t.Errorf("got %+v", got)
	}
	if conf, _ := parse("[commands]\nls\n"); conf.Dotfiles != nil {
		t.Error("no section should mean no dotfiles")
	}
	for _, bad := range []string{"path = ~/x", "repo = a/b\npath = /etc", "repo = a/b\npath = ~/../x", "repo = a/b\npath = ~/", "repo = --x", "rep = a/b"} {
		if _, err := parse("[dotfiles]\n" + bad + "\n"); err == nil {
			t.Errorf("%q should not parse", bad)
		}
	}
}

func TestDotfilesCloneURL(t *testing.T) {
	for in, want := range map[string]string{
		"me/dots":                      "https://github.com/me/dots.git",
		"me/me.github.io":              "https://github.com/me/me.github.io.git",
		"git@github.com:me/dots.git":   "git@github.com:me/dots.git",
		"https://example.com/dots.git": "https://example.com/dots.git",
	} {
		if got := (&DotfilesConf{Repo: in}).cloneURL(); got != want {
			t.Errorf("cloneURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLinkedFilesAreSkipped(t *testing.T) {
	conf := &SetupConf{Files: []FileEntry{
		{Dest: "/home/sprite/.tmux.conf", Mode: "always"},
		{Dest: "/home/sprite/.config/nvim/init.lua", Mode: "always"},
		{Dest: "/home/sprite/.config/other", Mode: "always"},
	}}
	got := GetAlwaysFiles(conf, LinkedPaths{".tmux.conf", ".config/nvim"})
	if len(got) != 1 || got[0].Dest != "/home/sprite/.config/other" {
		t.Errorf("got %+v", got)
	}
}
