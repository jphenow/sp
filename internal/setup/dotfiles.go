package setup

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/jphenow/sp/internal/sprite"
)

// DotfilesConf is the [dotfiles] section of setup.conf: a git repo that is
// cloned onto every sprite, installed once, and fast-forwarded on each connect.
type DotfilesConf struct {
	Repo    string // owner/repo on GitHub, or any git URL
	Path    string // clone location, relative to the home directory
	Install string // shell command run once in the clone; empty for none
}

// DotfilesResult is what a dotfiles run left behind on the sprite.
type DotfilesResult struct {
	Linked   LinkedPaths
	Warnings []string
}

// LinkedPaths lists home-relative paths on the sprite that are symlinks into
// the dotfiles clone. Pushing a file over one would either replace the link or
// write through it into the clone, so the other setup steps skip them.
type LinkedPaths []string

// Has reports whether rel (home-relative) is one of the links or is below one.
func (l LinkedPaths) Has(rel string) bool {
	for _, link := range l {
		if rel == link || strings.HasPrefix(rel, link+"/") {
			return true
		}
	}
	return false
}

// parseDotfilesLine applies one "key = value" line of the [dotfiles] section.
func parseDotfilesLine(d *DotfilesConf, line string) error {
	key, value, ok := strings.Cut(line, "=")
	if !ok {
		return fmt.Errorf("expected key = value")
	}
	value = strings.TrimSpace(value)
	switch strings.TrimSpace(key) {
	case "repo":
		if value == "" || strings.HasPrefix(value, "-") {
			return fmt.Errorf("invalid repo")
		}
		d.Repo = value
	case "path":
		rel := filepath.Clean(strings.TrimPrefix(value, "~/"))
		if !strings.HasPrefix(value, "~/") || rel == "." || !filepath.IsLocal(rel) {
			return fmt.Errorf("path must be a directory under ~/")
		}
		d.Path = rel
	case "install":
		d.Install = value
	default:
		return fmt.Errorf("unknown key (want repo, path or install)")
	}
	return nil
}

// cloneURL expands an owner/repo shorthand to its GitHub HTTPS URL and returns
// anything else unchanged.
func (d *DotfilesConf) cloneURL() string {
	if strings.Count(d.Repo, "/") == 1 && !strings.Contains(d.Repo, ":") && !strings.HasPrefix(d.Repo, "/") {
		return "https://github.com/" + d.Repo + ".git"
	}
	return d.Repo
}

// Prefixes of the lines dotfilesScript prints for parseDotfilesOutput.
const (
	dotfilesWarnPrefix = "sp-dotfiles-warn: "
	dotfilesLinkPrefix = "sp-dotfiles-link: "
)

// dotfilesScript returns the shell script that brings the clone up to date.
//
//   - No clone: clone it.
//   - A clone: fetch and fast-forward. Local edits and commits are never
//     discarded; git refuses the fast-forward if they are in the way.
//   - The install command runs once, until it has succeeded. An update does not
//     run it again: linked files are already current after the fast-forward.
//
// Problems are printed as warnings and never fail the script, so the list of
// links at the end always comes back.
func dotfilesScript(d *DotfilesConf) string {
	return fmt.Sprintf(`
DIR="$HOME"/%s
URL=%s
INSTALL=%s
export GIT_TERMINAL_PROMPT=0
warn() { echo "`+dotfilesWarnPrefix+`$1"; }
last() { printf '%%s\n' "$1" | grep . | tail -n 1; }
remote_git() {
  if [ -n "$GH_TOKEN" ]; then
    git -c credential.https://github.com.helper= \
      -c 'credential.https://github.com.helper=!f() { echo username=x-access-token; echo "password=$GH_TOKEN"; }; f' "$@"
  else
    git "$@"
  fi
}

# Two connects can arrive together; the second waits for the first's install.
if command -v flock >/dev/null 2>&1 && mkdir -p "$HOME/.cache"; then
  exec 9>"$HOME/.cache/sp-dotfiles.lock"
  flock 9
fi

if [ -d "$DIR/.git" ]; then
  if ! git -C "$DIR" rev-parse -q --verify '@{u}' >/dev/null 2>&1; then
    warn "$DIR is on a branch with no upstream; not updated"
  elif ! OUT=$(remote_git -C "$DIR" fetch -q 2>&1); then
    warn "couldn't fetch $URL: $(last "$OUT")"
  else
    OUT=$(git -C "$DIR" merge -q --ff-only '@{u}' 2>&1) || warn "$DIR not updated: $(last "$OUT")"
    [ "$(git -C "$DIR" rev-list --count '@{u}..HEAD')" = 0 ] || warn "$DIR has commits that aren't pushed"
  fi
  [ -z "$(git -C "$DIR" status --porcelain)" ] || warn "$DIR has uncommitted changes"
elif [ -e "$DIR" ]; then
  warn "$DIR exists but isn't a git clone; leaving it alone"
else
  OUT=$(remote_git clone -q -- "$URL" "$DIR" 2>&1) || warn "couldn't clone $URL: $(last "$OUT")"
fi

if [ -d "$DIR/.git" ] && [ -n "$INSTALL" ] && [ ! -e "$DIR/.git/sp-installed" ]; then
  LOG="$DIR/.git/sp-install.log"
  if (cd "$DIR" && sh -c "$INSTALL") </dev/null >"$LOG" 2>&1 9>&-; then
    touch "$DIR/.git/sp-installed"
  else
    warn "install failed, will retry on the next connect (log: $LOG): $(tail -n 1 "$LOG")"
  fi
fi

if REAL=$(cd "$DIR" 2>/dev/null && pwd -P); then
  for L in "$HOME"/.[!.]* "$HOME"/.claude/* "$HOME"/.ssh/* "$HOME"/.config/*; do
    [ -L "$L" ] || continue
    case "$(readlink -f "$L")" in
      "$REAL"/*) echo "`+dotfilesLinkPrefix+`${L#"$HOME"/}" ;;
    esac
  done
fi
true
`, shellQuote(d.Path), shellQuote(d.cloneURL()), shellQuote(d.Install))
}

// parseDotfilesOutput reads the marker lines dotfilesScript printed.
func parseDotfilesOutput(out string) DotfilesResult {
	var r DotfilesResult
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if w, ok := strings.CutPrefix(line, dotfilesWarnPrefix); ok {
			r.Warnings = append(r.Warnings, w)
		} else if l, ok := strings.CutPrefix(line, dotfilesLinkPrefix); ok {
			r.Linked = append(r.Linked, l)
		}
	}
	return r
}

// SyncDotfiles clones or updates the dotfiles on the sprite, in one call. It
// must finish before anything else writes config there, both because the
// install replaces files and because the result says which paths to skip.
//
// An error means the call itself failed and the links are unknown; everything
// that went wrong on the sprite is in the result's Warnings instead.
func SyncDotfiles(client *sprite.Client, spriteName string, d *DotfilesConf) (DotfilesResult, error) {
	env := map[string]string{}
	if token := LocalGhToken(); token != "" {
		env["GH_TOKEN"] = token
	}
	out, err := client.Exec(sprite.ExecOptions{
		Sprite:  spriteName,
		Env:     env,
		Command: []string{"sh", "-c", dotfilesScript(d)},
	})
	if err != nil {
		return DotfilesResult{}, fmt.Errorf("updating dotfiles: %w", err)
	}
	return parseDotfilesOutput(string(out)), nil
}

// LocalDotfilesWarning describes edits in this machine's own clone that sprites
// won't get, because they pull from the remote. Empty when there are none or
// there is no clone here.
func LocalDotfilesWarning(d *DotfilesConf) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, d.Path)
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return ""
	}
	var found []string
	if out, err := exec.Command("git", "-C", dir, "status", "--porcelain").Output(); err == nil && len(out) > 0 {
		found = append(found, "uncommitted changes")
	}
	if out, err := exec.Command("git", "-C", dir, "rev-list", "--count", "@{u}..HEAD").Output(); err == nil && strings.TrimSpace(string(out)) != "0" {
		found = append(found, "unpushed commits")
	}
	if len(found) == 0 {
		return ""
	}
	return fmt.Sprintf("~/%s on this machine has %s; sprites won't get them until they're pushed", d.Path, strings.Join(found, " and "))
}

// rcFileScript defines the shell function rc_file, which prints the file sp
// should write its own lines to for a given home-relative config file.
//
// That is the file itself, unless it is a symlink that reads a ".local"
// companion (~/.zshrc and ~/.zshrc.local). Editing such a link in place would
// swap it for a copy (sed -i) or change the dotfiles clone (>>).
const rcFileScript = `
rc_file() {
  if [ -L "$HOME/$1" ] && grep -qF "${1##*/}.local" "$HOME/$1" 2>/dev/null; then
    echo "$HOME/$1.local"
  else
    echo "$HOME/$1"
  fi
}
`
