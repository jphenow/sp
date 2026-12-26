package setup

import (
	"archive/tar"
	"compress/gzip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jphenow/sp/internal/progress"
	"github.com/jphenow/sp/internal/sprite"
)

// claudeConfigAllowlist enumerates the entries under ~/.claude/ that we
// upload to the sprite on every connect. Intentionally conservative:
//   - Preferences and global instructions (settings.json, CLAUDE.md)
//   - User-authored extensibility (commands, skills, plugins, agents,
//     keybindings) — the stuff the user presumably wants available in
//     every sprite claude session
//
// Deliberately excluded:
//   - projects/ (huge: per-project conversation history + memory)
//   - history.jsonl, sessions/, todos/, tasks/, plans/ (local state)
//   - cache/, debug/, downloads/, image-cache/, paste-cache/,
//     backups/, file-history/, session-env/, shell-snapshots/, ide/
//     (ephemeral / machine-local)
//   - statsig/, telemetry/, usage-data/, stats-cache.json (telemetry)
//
// Add to this list if a new Claude feature ships a user-facing config
// directory that should follow the user between machines.
// claudeConfigAllowlist enumerates the entries under ~/.claude/ that we
// upload to the sprite on every connect. Intentionally conservative:
//   - Preferences and global instructions (settings.json, CLAUDE.md)
//   - User-authored extensibility (commands, skills, plugins, agents,
//     keybindings, statusline) — the stuff the user presumably wants
//     available in every sprite claude session
//
// IMPORTANT: session state must NEVER be added here. The sprite builds
// its own conversation history, project memory, and session state — pushing
// the local machine's would clobber in-progress work. If you're tempted to
// add an entry, check it against claudeConfigDenylist first.
var claudeConfigAllowlist = []string{
	"CLAUDE.md",
	"settings.json",
	"settings.local.json",
	"keybindings.json",
	"statusline-command.sh",
	"commands",
	"skills",
	"plugins",
	"agents",
	"marketplace",
	"marketplaces",
}

// claudeConfigDenylist is a safety net: entries that must NEVER appear in
// the allowlist because they contain sprite-local session state that would
// be destroyed by a local→sprite push. PushClaudeConfig panics at init
// time if any of these are also in the allowlist, so a bad merge or
// refactor is caught immediately rather than silently nuking a user's
// conversation history on their next connect.
var claudeConfigDenylist = []string{
	"projects",
	"sessions",
	"history.jsonl",
	"backups",
	"file-history",
	"todos",
	"tasks",
	"plans",
	"statsig",
	"telemetry",
	"usage-data",
	"stats-cache.json",
	"cache",
	"debug",
	"downloads",
	"image-cache",
	"paste-cache",
	"session-env",
	"shell-snapshots",
	"ide",
}

// claudeConfigExclude lists paths WITHIN allowlisted entries that should
// be skipped during tar building. These are subdirectories that are large
// and/or unnecessary on the sprite — claude can fetch them itself.
// Paths are relative to ~/.claude/ and matched as prefixes.
var claudeConfigExclude = []string{
	// Full git clones of marketplace repos (~30MB). The sprite only needs
	// the plugin config JSONs + the small cache/ with installed plugin code.
	// Claude refetches marketplace repos on first plugin operation.
	"plugins/marketplaces",
	"plugins/repos",
	"plugins/data",
}

func init() {
	deny := make(map[string]bool, len(claudeConfigDenylist))
	for _, d := range claudeConfigDenylist {
		deny[d] = true
	}
	for _, a := range claudeConfigAllowlist {
		if deny[a] {
			panic("claudeConfigAllowlist contains denied entry: " + a)
		}
	}
}

// PushClaudeConfig tars the allow-listed entries under ~/.claude/ and
// extracts them into ~/.claude/ on the sprite. Called on every connect so
// local changes to preferences, skills, plugins, etc. propagate without
// needing an explicit sync. Symlinks (notably skills/ in the author's
// setup) are followed so the sprite sees real content.
//
// Entries in linked come from the sprite's dotfiles clone and are left out:
// extracting over a symlink replaces it with a copy.
//
// Returns nil if ~/.claude/ doesn't exist locally — the user just hasn't
// configured anything yet, nothing to push.
func PushClaudeConfig(client *sprite.Client, spriteName string, linked LinkedPaths) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("getting home directory: %w", err)
	}
	claudeDir := filepath.Join(home, ".claude")
	if _, err := os.Stat(claudeDir); err != nil {
		// No local .claude dir — nothing to push, not an error.
		return nil
	}

	// Gather the entries that actually exist. No point tarring nothing.
	var present []string
	for _, name := range claudeConfigAllowlist {
		if linked.Has(".claude/" + name) {
			continue
		}
		p := filepath.Join(claudeDir, name)
		if _, err := os.Stat(p); err == nil {
			present = append(present, name)
		}
	}
	if len(present) == 0 {
		return nil
	}

	tmpFile, err := os.CreateTemp("", "sp-claude-config-*.tar.gz")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}
	defer os.Remove(tmpFile.Name())
	defer tmpFile.Close()

	gw := gzip.NewWriter(tmpFile)
	tw := tar.NewWriter(gw)

	for _, name := range present {
		localPath := filepath.Join(claudeDir, name)
		if err := addToTarFollowingSymlinks(tw, claudeDir, localPath); err != nil {
			// Non-fatal: warn and skip. We want PushClaudeConfig to be
			// best-effort so a single broken entry (unreadable file,
			// stale symlink) doesn't block the whole connect flow.
			progress.WarnfFrom("claude-config", "Warning: packing %s: %v", name, err)
		}
	}

	if err := tw.Close(); err != nil {
		return fmt.Errorf("closing tar: %w", err)
	}
	if err := gw.Close(); err != nil {
		return fmt.Errorf("closing gzip: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("closing temp file: %w", err)
	}

	// Upload and extract in ONE call. The extract rides the dial the upload
	// already paid for — a sprite call spends nearly all its time connecting
	// and ~0.02s running the command, so splitting these doubled the cost for
	// nothing. UploadFilesRunning also brings the retry this push was missing;
	// the payload is small (~44K — the 40MB of plugins/marketplaces is
	// excluded), so a failure here is the API being flaky.
	//
	// mkdir -p first so a fresh sprite without ~/.claude/ doesn't fail the
	// extract. --strip is avoided because tar entries are already stored with
	// paths relative to ~/.claude/ (see addToTarFollowingSymlinks). Idempotent,
	// as UploadFilesRunning requires: re-extracting the same tar is a no-op.
	//
	// Removing the tarball is deliberately outside the success chain. The
	// uploaded file belongs to whoever the upload ran as and /tmp is sticky, so
	// the rm can come back "Operation not permitted" — which failed the whole
	// command, reported a config that had in fact extracted as "not pushed",
	// and made every retry re-upload the payload.
	const remoteTar = "/tmp/sp-claude-config.tar.gz"
	extract := "mkdir -p ~/.claude && cd ~/.claude && tar xzf " + remoteTar + " && { rm -f " + remoteTar + " || true; }"
	if err := UploadFilesRunning(client, spriteName, map[string]string{tmpFile.Name(): remoteTar}, extract); err != nil {
		return fmt.Errorf("pushing claude config: %w", err)
	}
	return nil
}

// addToTarFollowingSymlinks walks a path and adds all files to the tar,
// following symlinks so their real content is included. Paths inside the
// tar are stored relative to base (which is ~/.claude/) so extraction
// into ~/.claude/ on the sprite lands files in the right place.
//
// Entries whose relative path matches any prefix in claudeConfigExclude
// are silently skipped — this is how we keep the 30MB marketplace git
// repos out of the tar while still including the small plugin config
// files alongside them.
func addToTarFollowingSymlinks(tw *tar.Writer, base, path string) error {
	info, err := os.Stat(path) // Stat follows symlinks; Lstat would not
	if err != nil {
		return fmt.Errorf("stat %s: %w", path, err)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return fmt.Errorf("rel %s: %w", path, err)
	}

	// Check excludes — skip entire subtrees that match.
	for _, excl := range claudeConfigExclude {
		if rel == excl || strings.HasPrefix(rel, excl+"/") {
			return nil
		}
	}

	if !info.IsDir() {
		return writeTarFile(tw, path, rel, info)
	}

	// Directory entry
	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("header for %s: %w", path, err)
	}
	hdr.Name = rel + "/"
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("writing dir header for %s: %w", rel, err)
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		return fmt.Errorf("reading dir %s: %w", path, err)
	}
	for _, entry := range entries {
		child := filepath.Join(path, entry.Name())
		if err := addToTarFollowingSymlinks(tw, base, child); err != nil {
			return err
		}
	}
	return nil
}

// writeTarFile writes a single regular file into the tar with the given
// tar-relative name.
func writeTarFile(tw *tar.Writer, srcPath, relName string, info os.FileInfo) error {
	// Skip sockets, devices, pipes — nothing useful for config sync.
	mode := info.Mode()
	if mode&(os.ModeSocket|os.ModeDevice|os.ModeNamedPipe|os.ModeCharDevice) != 0 {
		return nil
	}

	hdr, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return fmt.Errorf("header for %s: %w", srcPath, err)
	}
	// Normalize to forward slashes; tar stores POSIX paths even when
	// written on Windows (not relevant here, but defensive).
	hdr.Name = strings.ReplaceAll(relName, string(filepath.Separator), "/")
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("writing header for %s: %w", relName, err)
	}

	f, err := os.Open(srcPath)
	if err != nil {
		return fmt.Errorf("opening %s: %w", srcPath, err)
	}
	defer f.Close()
	if _, err := io.Copy(tw, f); err != nil {
		return fmt.Errorf("copying %s: %w", srcPath, err)
	}
	return nil
}

// claudeLauncherRepairMarker prefixes the one line the repair snippet prints
// when it actually repoints a launcher, so the caller can surface that without
// having to interpret anything else the remote script wrote.
const claudeLauncherRepairMarker = "sp-launcher-repaired: "

// claudeLauncherRepairScript returns a shell snippet that repoints a stale
// ~/.local/bin/claude at the newest Claude-managed build.
//
// Some sprite images bake a pinned claude binary under
// ~/.local/share/sprite-agents/claude/ and point the launcher straight at it.
// `claude update` then downloads correctly into ~/.local/share/claude/versions/
// but won't touch a launcher that isn't already a symlink into versions/, so
// updating is inert: the sprite keeps running the pinned build while unused
// downloads pile up (855MB of them on one sprite here). Repointing is the whole
// fix — a managed launcher is itself just a symlink into versions/, so there is
// nothing to download.
//
// Deliberately narrow, and silent unless it does something:
//
//   - Acts only when the launcher resolves into sprite-agents/. A genuine
//     launcher, a hand-rolled wrapper, or no file at all is left alone.
//   - Repoints in ONE command. Unlinking first would leave no claude on PATH,
//     with nothing to recreate it until the next `claude update`.
//   - Picks the newest EXECUTABLE entry in version order. A lexical max sorts
//     2.1.9 above 2.1.287, and a non-executable entry is a partial download
//     rather than something to aim a launcher at.
//   - Does nothing when versions/ is missing or empty: fetching an installer
//     is not a thing to do on someone's connect path.
//   - Cannot fail its host script. This rides the settings merge, and the
//     settings merge matters more than the repair.
func claudeLauncherRepairScript() string {
	return `
( set -e
  L="$HOME/.local/bin/claude"
  [ -L "$L" ] || exit 0
  # The stored target, not readlink -f: -f additionally resolves symlinks in
  # the PATH PREFIX (so a $HOME with a linked component stops matching) and on
  # BSD it fails outright on a dangling link — which is the most broken state
  # of all, the pinned binary deleted and no working claude at all. Both forms
  # of $HOME are matched since either can appear in the stored path.
  T=$(readlink "$L" 2>/dev/null) || exit 0
  [ -n "$T" ] || exit 0
  H=$(cd "$HOME" 2>/dev/null && pwd -P) || H="$HOME"
  case "$T" in
    "$HOME/.local/share/sprite-agents/claude/"*) ;;
    "$H/.local/share/sprite-agents/claude/"*) ;;
    *) exit 0 ;;
  esac
  V="$HOME/.local/share/claude/versions"
  [ -d "$V" ] || exit 0
  N=$(ls -1 "$V" 2>/dev/null | sort -rV | while read -r v; do
        [ -x "$V/$v" ] && { echo "$v"; break; }
      done)
  [ -n "$N" ] || exit 0
  ln -sfn "$V/$N" "$L"
  echo "` + claudeLauncherRepairMarker + `$N"
) 2>/dev/null || true
`
}

// ReportClaudeLauncherRepair surfaces the repair, if one happened, from the
// output of the script the snippet was composed into. Worth a line: it explains
// why the sprite's claude version changed out from under the user.
func ReportClaudeLauncherRepair(out []byte) {
	for _, line := range strings.Split(string(out), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), claudeLauncherRepairMarker); ok {
			progress.Warnf("Repaired a stale Claude launcher on the sprite; it now runs %s. Older builds under ~/.local/share/claude/versions/ are left in place.", v)
		}
	}
}

// nativeClaudeScript returns a script that leaves ~/.local/bin/claude as an
// up-to-date native install, and prints what `claude --version` then says.
//
// It installs with whichever claude the sprite already has, or updates the
// native build when there is one. A launcher that is neither native nor the
// image's pinned build was put there by someone, so it is left alone. The
// repair runs after the install because `claude install` may not replace a
// launcher aimed at the pinned build.
func nativeClaudeScript() string {
	return `
L="$HOME/.local/bin/claude"
native() {
  case "$(readlink "$L")" in
    */.local/share/claude/versions/*) [ -x "$L" ] ;;
    *) false ;;
  esac
}
if native; then
  "$L" update || exit 1
else
  if [ -e "$L" ] || [ -L "$L" ]; then
    case "$(readlink "$L")" in
      */.local/share/claude/versions/*|*/.local/share/sprite-agents/claude/*) ;;
      *) echo "$L is not a native install; leaving it alone"; exit 0 ;;
    esac
  fi
  # sp aliases claude in ~/.profile, and command -v would print the alias.
  unalias claude 2>/dev/null
  C=$(command -v claude) || { echo "no claude on PATH to install from"; exit 1; }
  "$C" install latest || exit 1
fi
` + claudeLauncherRepairScript() + `
native || { echo "$L is still not a native install"; exit 1; }
"$L" --version
`
}

// EnsureNativeClaude installs or updates the native Claude Code build on the
// sprite and returns the last line the script printed, normally the version.
//
// It downloads a build, so it belongs in attended setup rather than on the
// connect path.
func EnsureNativeClaude(client *sprite.Client, spriteName, org string) (string, error) {
	out, err := client.Exec(sprite.ExecOptions{
		Sprite: spriteName, Org: org,
		Command: []string{"sh", "-lc", nativeClaudeScript()},
	})
	text := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("installing Claude Code on %s: %w\n%s", spriteName, err, text)
	}
	return text[strings.LastIndex(text, "\n")+1:], nil
}
