package sprite

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// runCapture runs a sprite CLI command, returning stdout and — on failure — an
// error carrying the tail of stderr.
//
// The API commands parse JSON from stdout, so CombinedOutput isn't an option;
// but plain .Output() drops stderr entirely, which is where the sprite CLI puts
// the only useful part of a failure. That's how a platform outage surfaced as
// the bare, undiagnosable "exit status 35" instead of
// "curl: (35) Recv failure: Connection reset by peer".
func runCapture(args ...string) ([]byte, error) {
	cmd := exec.Command("sprite", args...)
	// Run from a neutral directory. `sprite api` reads a `.sprite` context file
	// from the working directory (or any parent) and, when it finds one, aims
	// the request at THAT sprite: from anywhere under a directory holding one,
	// `api /sprites` became `/v1/sprites/<that sprite>/sprites` and returned
	// nothing. sp always names the sprite it means, so ambient context is only
	// ever a hazard here.
	cmd.Dir = os.TempDir()
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if msg := lastMeaningfulLine(stderr.String()); msg != "" {
			return out, fmt.Errorf("%w: %s", err, msg)
		}
		return out, err
	}
	return out, nil
}

// lastMeaningfulLine picks the final non-empty line of stderr, which for the
// sprite CLI is the actual failure (curl progress meters and "Calling API:"
// banners precede it).
func lastMeaningfulLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" {
			return l
		}
	}
	return ""
}

// Client provides access to the Sprites API and CLI.
type Client struct {
	org string // default organization
}

// NewClient creates a new sprite client with an optional default organization.
func NewClient(org string) *Client {
	return &Client{org: org}
}

// List returns all sprites visible to the current user from the Sprites API.
func (c *Client) List() ([]Info, error) {
	var all []Info
	cursor := ""
	for {
		args := []string{"api"}
		if c.org != "" {
			args = append(args, "-o", c.org)
		}
		path := "/sprites"
		if cursor != "" {
			path += "?continuation_token=" + url.QueryEscape(cursor)
		}
		args = append(args, path)

		out, err := listPage(args)
		if err != nil {
			return nil, err
		}

		var resp ListResponse
		if err := json.Unmarshal(out, &resp); err != nil {
			return nil, fmt.Errorf("parsing sprite list (%d bytes, starting %.60q): %w", len(out), out, err)
		}
		all = append(all, resp.Sprites...)
		// Follow pagination: a truncated first page would otherwise read as
		// "that sprite doesn't exist" and send connect off to create it.
		if !resp.HasMore || resp.NextContinuationToken == nil || *resp.NextContinuationToken == "" {
			return all, nil
		}
		cursor = *resp.NextContinuationToken
	}
}

// listAttempts is how many times listPage will ask for a page the API answered
// with something other than a listing.
const listAttempts = 4

// Both of these are variables only so tests can replace them.
var (
	// listCapture runs the CLI command that fetches one page.
	listCapture = runCapture
	// listRetryDelay is the wait before the first retry; it doubles after
	// each one, so the attempts span about seven seconds.
	listRetryDelay = time.Second
)

// listPage fetches one page of the sprite listing, retrying when the API
// answers with an empty body or a bare error instead of a listing.
//
// Both arrive with a SUCCESSFUL exit status, so they aren't errors the CLI
// reports. An empty body surfaced as "parsing sprite list: unexpected end of
// JSON input" and, before that error existed, as sp deciding a live sprite
// didn't exist. The API also answers a moment of unavailability with the bare
// text "service_unavailable", which failed sp connect outright as a JSON
// error. Both are transient (a dropped connection mid-body, or the API briefly
// unable to answer), so retry, and if it persists say what the API actually
// said rather than blaming the JSON.
func listPage(args []string) ([]byte, error) {
	var out []byte
	delay := listRetryDelay
	for attempt := 1; attempt <= listAttempts; attempt++ {
		start := time.Now()
		var err error
		out, err = listCapture(args...)
		record("api", args[len(args)-1], start, err)
		if err != nil {
			return nil, fmt.Errorf("listing sprites: %w", err)
		}
		if isListing(out) {
			return out, nil
		}
		if attempt < listAttempts {
			time.Sleep(delay)
			delay *= 2
		}
	}
	if len(bytes.TrimSpace(out)) == 0 {
		return nil, fmt.Errorf("listing sprites: the Sprites API returned an empty response %d times; check your network connection or api.sprites.dev", listAttempts)
	}
	return nil, fmt.Errorf("listing sprites: the Sprites API answered %.60q instead of a listing %d times; try again shortly", bytes.TrimSpace(out), listAttempts)
}

// isListing reports whether out could be a page of the listing: a JSON object.
// Anything else -- nothing at all, or a bare error like "service_unavailable"
// -- is the API failing to answer, not an answer.
func isListing(out []byte) bool {
	return bytes.HasPrefix(bytes.TrimSpace(out), []byte("{"))
}

// FindFirst returns the first of the given names that exists, from ONE listing.
//
// Used to prefer a sprite's older "--" name over the name sp would generate
// today: "--" became a reserved separator server-side on 2026-09-17, so new
// sprites are named with single dashes, but sprites created before that must
// still be found. Checking both spellings in one call keeps that from costing
// an extra round trip.
func (c *Client) FindFirst(names ...string) (*Info, bool, error) {
	sprites, err := c.List()
	if err != nil {
		return nil, false, err
	}
	byName := make(map[string]*Info, len(sprites))
	for i := range sprites {
		byName[sprites[i].Name] = &sprites[i]
	}
	for _, name := range names {
		if info, ok := byName[name]; ok && info.ID != "" {
			return info, true, nil
		}
	}
	return nil, false, nil
}

// Get returns a single sprite's info by name, or nil if no sprite has that name.
//
// It finds the sprite in the org listing rather than asking for the sprite
// directly. `/v1/sprites/<name>/` is the HTTP PROXY into the sprite, not a
// metadata endpoint: when the sprite can't be reached it answers
// {"error":"failed to access sprite"}, which unmarshals into an empty Info with
// no error at all. That read as "this sprite does not exist" and sent connect
// to Create, on a sprite that was alive the whole time.
func (c *Client) Get(name string) (*Info, error) {
	sprites, err := c.List()
	if err != nil {
		return nil, fmt.Errorf("getting sprite %q: %w", name, err)
	}
	for i := range sprites {
		if sprites[i].Name == name {
			return &sprites[i], nil
		}
	}
	return nil, nil
}

// Create creates a new sprite with the given name. Returns once the sprite exists
// but does not wait for it to be fully ready.
func (c *Client) Create(name string) error {
	// --skip-console: the single-dash spelling is deprecated ("Warning:
	// -skip-console is deprecated, use --skip-console instead").
	args := []string{"create", "--skip-console"}
	if c.org != "" {
		args = append(args, "-o", c.org)
	}
	args = append(args, name)

	cmd := exec.Command("sprite", args...)
	start := time.Now()
	out, err := cmd.CombinedOutput()
	record("create", name, start, err)
	if err != nil {
		return fmt.Errorf("creating sprite %q: %w\n%s", name, err, string(out))
	}
	return nil
}

// Destroy destroys a sprite by name. Always passes --force to skip the
// interactive confirmation prompt — callers are expected to do their own
// confirmation up-front (e.g. sp rm's safety rails, sp prune's dry-run).
// Without --force, sprite destroy blocks on a tty prompt that CombinedOutput
// never answers, so the caller hangs indefinitely.
func (c *Client) Destroy(name string) error {
	args := []string{"destroy", "--force"}
	if c.org != "" {
		args = append(args, "-o", c.org)
	}
	args = append(args, name)

	cmd := exec.Command("sprite", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("destroying sprite %q: %w\n%s", name, err, string(out))
	}
	return nil
}

// Exec runs a command on a sprite and returns its combined output.
// Interactive (TTY) sessions build their args with BuildExecArgs instead.
func (c *Client) Exec(opts ExecOptions) ([]byte, error) {
	args := c.BuildExecArgs(opts)
	// --debug is a global flag, so it precedes the subcommand. It writes to the
	// named file and leaves stdout clean (verified), so CombinedOutput is
	// unaffected. The log is analyzed only if this call turns out slow.
	debugFlag, finishDebug := withDebugLog()
	if debugFlag != "" {
		args = append([]string{debugFlag}, args...)
	}
	cmd := exec.Command("sprite", args...)
	start := time.Now()
	detail := describeExec(opts)
	id := beginCall(detail, start)
	out, err := cmd.CombinedOutput()
	endCall(id)
	dur := time.Since(start)
	if gap := finishDebug(dur); gap != "" {
		detail += " [" + gap + "]"
	}
	record("exec", detail, start, err)
	if err != nil {
		return out, fmt.Errorf("exec on sprite %q: %w\n%s", opts.Sprite, err, string(out))
	}
	return out, nil
}

// BuildExecArgs constructs the argument list for sprite exec.
// Exported for use by the connect command which needs the raw args for process replacement.
func (c *Client) BuildExecArgs(opts ExecOptions) []string {
	args := []string{"exec"}
	org := opts.Org
	if org == "" {
		org = c.org
	}
	if org != "" {
		args = append(args, "-o", org)
	}
	if opts.Sprite != "" {
		args = append(args, "-s", opts.Sprite)
	}
	if opts.TTY {
		args = append(args, "--tty")
	} else {
		// sp never pipes anything into a sprite exec: these calls capture
		// output and leave the child's stdin on /dev/null. The CLI cannot see
		// the difference — a stdin that is not a terminal looks like piped
		// input — so it forwards it implicitly and, because it cannot prove
		// keystrokes were delivered, turns off its own reconnection. Every
		// setup command was therefore one dropped packet away from failing.
		// Saying so explicitly keeps them reconnectable.
		args = append(args, "--no-stdin")
	}
	if opts.Dir != "" {
		args = append(args, "--dir", opts.Dir)
	}
	if opts.Detach {
		args = append(args, "-detach")
	}
	if len(opts.Env) > 0 {
		var envParts []string
		for k, v := range opts.Env {
			envParts = append(envParts, k+"="+v)
		}
		args = append(args, "--env", strings.Join(envParts, ","))
	}
	// Multi-char flags must use the double-dash long form: the sprite CLI's
	// flag parser treats a single-dash multi-char token as grouped
	// shorthands (e.g. `-file` -> `-f -i -l -e`), which fails on the second
	// occurrence with "unknown shorthand flag: 'f'". Only -o/-s are real
	// single-char shorthands.
	for local, remote := range opts.Files {
		args = append(args, "--file", local+":"+remote)
	}
	// The sprite CLI requires a `--` separator before the command so that
	// command flags (e.g. `sh -c`) aren't parsed as sprite's own flags.
	// Without it, `sprite exec -s <name> sh -c '...'` fails with
	// "unknown shorthand flag: 'c'" and exit status 2.
	if len(opts.Command) > 0 {
		args = append(args, "--")
		args = append(args, opts.Command...)
	}
	return args
}

// StartProxy starts a sprite proxy for port forwarding and returns the command
// (which runs as a background process). Caller is responsible for managing the process.
// Stderr is captured in a buffer so callers can read proxy error output if it exits.
func (c *Client) StartProxy(opts ProxyOptions) (*exec.Cmd, error) {
	args := []string{"proxy"}
	org := opts.Org
	if org == "" {
		org = c.org
	}
	if org != "" {
		args = append(args, "-o", org)
	}
	if opts.Sprite != "" {
		args = append(args, "-s", opts.Sprite)
	}
	args = append(args, opts.Ports...)

	cmd := exec.Command("sprite", args...)
	// Capture stderr so we can diagnose proxy failures
	cmd.Stderr = &bytes.Buffer{}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting proxy for sprite %q: %w", opts.Sprite, err)
	}
	return cmd, nil
}

// ProxyStderr returns the captured stderr from a proxy command, if available.
func ProxyStderr(cmd *exec.Cmd) string {
	if cmd == nil || cmd.Stderr == nil {
		return ""
	}
	if buf, ok := cmd.Stderr.(*bytes.Buffer); ok {
		return buf.String()
	}
	return ""
}

// SetIdleTimeout raises how long the sprite keeps running once nothing is
// using it, by updating its configuration.
//
// The server's own default is 30 seconds, measured from the moment the last
// exec, shell, connection or keep-awake lease goes away. That suits a sprite
// driven by an API; it is far too short for one holding a tmux session, where
// the thing that stops using the sprite is usually a dropped connection that
// is about to be re-established.
//
// The update answers with an NDJSON stream, so a refusal arrives as an event
// inside a successful response rather than as a non-zero exit.
// ErrIdleTimeoutUnsupported is returned when the sprite is not of a kind that
// has a configurable idle timeout at all. It is a property of the sprite, not
// a failure: nothing the caller does will make the same call succeed, so there
// is nothing to report and nothing to retry.
var ErrIdleTimeoutUnsupported = errors.New("this sprite has no configurable idle timeout")

func (c *Client) SetIdleTimeout(name string, d time.Duration) error {
	args := []string{"api"}
	if c.org != "" {
		args = append(args, "-o", c.org)
	}
	args = append(args, "/sprites/"+name, "--",
		"-X", "PUT",
		"-H", "Content-Type: application/json",
		"-d", fmt.Sprintf(`{"config":{"idle_timeout_ms":%d}}`, d.Milliseconds()))

	start := time.Now()
	out, err := runCapture(args...)
	record("api", "config-update", start, err)
	if err != nil {
		return err
	}
	if bytes.Contains(out, []byte(`"error"`)) {
		if bytes.Contains(out, []byte("not_provider_sprite")) {
			return ErrIdleTimeoutUnsupported
		}
		return fmt.Errorf("the API refused the change: %s", lastMeaningfulLine(string(out)))
	}
	return nil
}

// Exists checks if a sprite with the given name exists by attempting to get it.
// Returns true only when the API returns a sprite with a non-empty ID.
func (c *Client) Exists(name string) (bool, error) {
	_, ok, err := c.ExistsInfo(name)
	return ok, err
}

// ExistsInfo is Exists plus the Info it already had to fetch to answer. Callers
// that want the sprite's Status (running / warm / cold) should use this rather
// than a second Get — the whole reason to know the status is that a cold sprite
// makes every subsequent call expensive, so paying an extra round trip to learn
// it would be self-defeating. Info is nil when the answer came from the list
// fallback or the sprite doesn't exist.
func (c *Client) ExistsInfo(name string) (*Info, bool, error) {
	info, err := c.Get(name)
	if err != nil {
		return nil, false, fmt.Errorf("checking sprite existence: %w", err)
	}
	// Guard against a listing entry with no id.
	if info == nil || info.ID == "" {
		return nil, false, nil
	}
	return info, true, nil
}

// Sessions lists active tmux/exec sessions on a sprite.
func (c *Client) Sessions(name string) (string, error) {
	args := []string{"sessions", "list"}
	if c.org != "" {
		args = append(args, "-o", c.org)
	}
	args = append(args, "-s", name)

	out, err := exec.Command("sprite", args...).Output()
	if err != nil {
		return "", fmt.Errorf("listing sessions for sprite %q: %w", name, err)
	}
	return string(out), nil
}

// UploadBinary installs a gzipped local file at remotePath on the sprite,
// decompressing it there and marking it executable.
//
// Uploads go through a proxy that rejects large bodies with HTTP 413: an
// 18.7 MB sp binary fails, while 12.9 MB succeeds, putting the ceiling
// somewhere around 16 MB. Shipping the binary gzipped (about 5 MB once it is
// also built with -s -w) keeps it well under that as sp grows.
//
// A checksum of the last upload is kept beside the binary and checked first.
// Re-uploading an unchanged 5 MB binary on every deploy is what earns an
// HTTP 429, which is easy to do while iterating on a service.
func (c *Client) UploadBinary(spriteName, org, localGz, remotePath string) error {
	sum, err := fileSHA256(localGz)
	if err != nil {
		return err
	}
	stampPath := remotePath + ".sha256"

	if c.remoteStampMatches(spriteName, org, stampPath, sum) {
		return nil
	}

	staged := "/tmp/" + filepath.Base(remotePath) + ".gz"
	// Execs run as the unprivileged "sprite" user, while the usual install
	// target (/usr/local/bin) is root-owned — a plain redirect there fails with
	// "Permission denied". Writing through tee under sudo, and only when the
	// directory isn't already writable, keeps this working in both cases
	// without assuming sudo exists.
	script := fmt.Sprintf(`set -e
DIR=%[1]s
DEST=%[2]s
SRC=%[3]s
STAMP=%[4]s
SUM=%[5]s
SUDO=
[ -w "$DIR" ] || SUDO=sudo
$SUDO mkdir -p "$DIR"
# Write beside the target and rename over it. A service already running this
# binary holds its inode open, and truncating that in place fails with
# ETXTBSY ("Text file busy"); rename swaps the path atomically while the
# running process keeps the old inode until it restarts.
gunzip -c "$SRC" | $SUDO tee "$DEST.new" > /dev/null
$SUDO chmod +x "$DEST.new"
$SUDO mv -f "$DEST.new" "$DEST"
printf '%%s' "$SUM" | $SUDO tee "$STAMP" > /dev/null
# Best-effort cleanup: uploads land owned by another user in a sticky /tmp, so
# an unprivileged rm fails with "Operation not permitted". The staged file is
# overwritten by the next install either way, and failing to tidy it is not a
# reason to fail an install that already succeeded.
rm -f "$SRC" 2>/dev/null || $SUDO rm -f "$SRC" 2>/dev/null || true
`, shellQuote(filepath.Dir(remotePath)), shellQuote(remotePath), shellQuote(staged),
		shellQuote(stampPath), shellQuote(sum))

	out, err := c.Exec(ExecOptions{
		Sprite:  spriteName,
		Org:     org,
		Command: []string{"sh", "-c", script},
		Files:   map[string]string{localGz: staged},
	})
	if err != nil {
		detail := strings.TrimSpace(string(out))
		// Repeated multi-megabyte uploads get rate limited. Say so plainly:
		// the raw "HTTP 429" from the uploader reads like a bug in sp.
		if strings.Contains(detail, "HTTP 429") {
			return fmt.Errorf("upload to %s was rate limited — wait a few minutes and run this again; "+
				"an unchanged binary is skipped, so only a rebuilt one re-uploads", spriteName)
		}
		return fmt.Errorf("installing %s on %s: %w\n%s", remotePath, spriteName, err, detail)
	}
	return nil
}

// remoteStampMatches reports whether the sprite already has this exact binary,
// by comparing the checksum recorded next to it. Any failure reads as "no",
// so an unreadable stamp costs an upload rather than skipping a needed one.
func (c *Client) remoteStampMatches(spriteName, org, stampPath, sum string) bool {
	out, err := c.Exec(ExecOptions{
		Sprite:  spriteName,
		Org:     org,
		Command: []string{"sh", "-c", fmt.Sprintf("cat %s 2>/dev/null || true", shellQuote(stampPath))},
	})
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == sum
}

// fileSHA256 returns the hex-encoded SHA-256 of a file.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", fmt.Errorf("reading %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", fmt.Errorf("hashing %s: %w", path, err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// shellQuote wraps a value in single quotes for safe use in a shell command.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
