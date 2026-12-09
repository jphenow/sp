// Package keepalive holds a sprite in the Active state, so it doesn't
// idle-pause while someone is working on it: through the guest's keep-awake
// lease on Sprites 2 guests, and through the sprite Tasks API on classic ones.
//
// It lives in its own package because two callers need it: the CLI commands
// that hold a sprite for an interactive session, and the hub, which holds a
// sprite on behalf of a phone that cannot keep a connection open.
package keepalive

import (
	"fmt"
	"os/exec"
	"syscall"
	"time"

	"github.com/jphenow/sp/internal/sprite"
)

// TaskName is the Tasks API task name sp uses to hold a sprite Active.
// A single fixed name means reconnects/restarts refresh the same hold rather
// than stacking duplicate tasks.
const TaskName = "sp-keepalive"

// GenFile holds the generation token of the heartbeat that currently
// owns the hold. A new heartbeat claims ownership by overwriting it; each loop
// re-reads the file every tick and exits when it no longer holds its own token.
//
// This is deliberately a cooperative handshake rather than killing the previous
// loop by PID: sprite PIDs are small and reset on every cold restart, while
// files under /tmp survive, so a stale PID file routinely points at an unrelated
// process by the time we'd act on it — including the user's tmux server (tmux
// runs at PIDs like 114/396 on a sprite). Killing it took down tmux and Claude,
// which then looked like "my session was replaced by a fresh shell". Never kill
// a PID read from a file that outlives the process namespace.
const GenFile = "/tmp/sp-keepalive.gen"

// OwnerFile records, for the heartbeat that owns the hold, its generation
// token, its deadline (epoch seconds, 0 = none) and when it last ticked:
// "<gen> <deadline> <beat>". The owner rewrites it every tick.
//
// It exists so a session hold can tell that a longer hold is already running
// and leave it alone. Without it a new loop always took over, and a session
// hold releases when its session ends -- so `sp keepalive --for 5d` followed
// by one `sp connect` held the sprite only until that session ended, days
// early.
//
// Liveness comes from the beat, not from a PID, for the reason GenFile gives:
// /tmp survives a cold restart while the processes and the PID numbering do
// not. A loop that died -- crashed, or lost with the sprite's processes --
// leaves a file whose beat stops moving, and once it is older than
// ownerStaleAfter nobody yields to it any more. The gen token ties the file
// to the current GenFile owner, so a file left behind by one loop is never
// read as describing another (such as one started by an older sp that does
// not write this file).
const OwnerFile = "/tmp/sp-keepalive.owner"

// ownerStaleAfter is how old an owner's beat may be before a session hold
// treats that owner as dead and takes over. Four 15s ticks: long enough that
// one slow renewal does not read as death, short enough that a dead hold
// stops blocking new ones within a minute.
const ownerStaleAfter = 60 * time.Second

// Options configures a hold.
type Options struct {
	// Sprite is the sprite to hold Active.
	Sprite string
	// Org is the sprite's organization; empty uses the CLI default.
	Org string
	// For is how long to hold. Zero means no deadline.
	For time.Duration
	// IdleSession enables idle-exit: the hold releases once that tmux pane
	// has been unchanged for ~60s.
	IdleSession string
	// WatchSession ties the hold to a tmux session's lifetime: it releases
	// the moment that session disappears.
	WatchSession string
}

// Script builds the on-sprite shell loop that holds the sprite Active. It
// renews the hold every 15s (each renewal lasts 2m, giving several missed-beat
// margin). It exits (releasing the hold) on the first of:
//   - deadlineEpoch reached (0 = no deadline / cap);
//   - idleSession non-empty AND its tmux pane unchanged for ~60s (keep-warm:
//     stop billing once Claude reaches an idle prompt);
//   - watchSession non-empty AND that tmux session no longer exists (session-
//     tied: hold while the session lives, release the moment it's killed).
//
// A session hold (idleSession or watchSession set) yields to a running hold
// that lasts at least as long: if the owner in OwnerFile is alive and has no
// deadline or a later one, the new loop exits at once without claiming
// GenFile, leaving that hold and its release to its owner. An explicit hold
// (neither set: `sp keepalive`, `sp rc`, the bridge) always takes over, so a
// deliberate `sp keepalive --for 10m` still replaces a longer hold, and
// `--stop` still ends any hold. Only session holds yield because they are the
// ones started implicitly, on every connect and reconnect, and they end with
// the session: taking over meant releasing someone else's longer hold on the
// way out.
//
// idleSession and watchSession are mutually exclusive in practice — idle-exit
// suits a foreground disconnect, session-tie suits "keep it reachable until I
// end the session" (e.g. --rc, where an idle prompt means you're on your phone).
//
// How the hold is taken depends on the guest, and the loop decides that itself,
// once, when it starts. Sprites 2 guests have no Tasks API -- `sprite-env curl`
// is an unknown command there, so a Tasks-only loop ran, failed every beat
// silently, and the sprite slept ~15 minutes after the laptop went away even
// though a hold was "running". They have a renewable keep-awake lease instead
// (at most an hour per call), which classic guests lack. Probing on the sprite
// rather than from the laptop costs no extra exec, and the loop runs long after
// the laptop is gone anyway.
func Script(deadlineEpoch int64, idleSession, watchSession string) string {
	// One tick = 15s. Idle after 4 unchanged ticks (~60s). PUT refreshes an
	// existing task; on the first tick (or after expiry) PUT 404s and POST
	// creates it. Ownership is handed over via the generation file rather than
	// by signalling the previous loop — see GenFile for why.
	yield := 0
	if idleSession != "" || watchSession != "" {
		yield = 1
	}
	return fmt.Sprintf(`GENFILE='%[1]s'
OWNERFILE='%[6]s'
DEADLINE=%[3]d
# A session hold leaves a live hold that runs at least as long alone, without
# claiming it -- see OwnerFile. The owner file only counts when it belongs to
# the current GenFile owner and its beat is recent.
if [ %[7]d -eq 1 ]; then
  OWNER=$(cat "$GENFILE" 2>/dev/null)
  set -- $(cat "$OWNERFILE" 2>/dev/null)
  if [ -n "$OWNER" ] && [ "$1" = "$OWNER" ] && [ $(($(date +%%s) - ${3:-0})) -lt %[8]d ]; then
    if [ "${2:-0}" -eq 0 ] || { [ "$DEADLINE" -ne 0 ] && [ "$2" -gt "$DEADLINE" ]; }; then exit 0; fi
  fi
fi
GEN="$$-$(date +%%s)"
echo "$GEN" > "$GENFILE"
TASK='%[2]s'
IDLE_SESSION='%[4]s'
WATCH_SESSION='%[5]s'
# Sprites 2 guests answer keep-awake; classic guests only have the Tasks API.
if sprite-env keep-awake status >/dev/null 2>&1; then KEEP_AWAKE=1; else KEEP_AWAKE=0; fi
LAST=''
IDLE=0
SEEN=0
GONE=0
while :; do
  # Step aside if a newer heartbeat claimed the hold, or --stop cleared it.
  [ "$(cat "$GENFILE" 2>/dev/null)" = "$GEN" ] || exit 0
  NOW=$(date +%%s)
  # Beat: tell a later session hold that this one is alive and how long it
  # runs. Written aside and renamed so a reader never sees half a line.
  echo "$GEN $DEADLINE $NOW" > "$OWNERFILE.$$" && mv -f "$OWNERFILE.$$" "$OWNERFILE"
  if [ "$DEADLINE" -ne 0 ] && [ "$NOW" -ge "$DEADLINE" ]; then break; fi
  # Session-tie: hold until the watched session exists and then disappears.
  # SEEN avoids exiting during the startup window before the session is created;
  # GONE requires several consecutive misses so a transient tmux hiccup (e.g.
  # while the sprite resumes from a warm pause) doesn't drop the hold for good.
  if [ -n "$WATCH_SESSION" ]; then
    if tmux has-session -t "$WATCH_SESSION" 2>/dev/null; then
      SEEN=1
      GONE=0
    elif [ "$SEEN" -eq 1 ]; then
      GONE=$((GONE + 1))
      if [ "$GONE" -ge 4 ]; then break; fi
    fi
  fi
  if [ -n "$IDLE_SESSION" ]; then
    H=$(tmux capture-pane -t "$IDLE_SESSION" -p 2>/dev/null | sha256sum | cut -d' ' -f1)
    if [ "$H" = "$LAST" ]; then
      IDLE=$((IDLE + 1))
      if [ "$IDLE" -ge 4 ]; then break; fi
    else
      IDLE=0
    fi
    LAST="$H"
  fi
  if [ "$KEEP_AWAKE" -eq 1 ]; then
    sprite-env keep-awake --for 2m >/dev/null 2>&1
  else
    sprite-env curl -X PUT "/v1/tasks/$TASK" -d '{"expire":"2m"}' >/dev/null 2>&1 \
      || sprite-env curl -X POST /v1/tasks -d "{\"name\":\"$TASK\",\"expire\":\"2m\"}" >/dev/null 2>&1
  fi
  sleep 15
done
# Only release the task if we still own the hold — a newer heartbeat may have
# taken over while we were finishing up.
if [ "$(cat "$GENFILE" 2>/dev/null)" = "$GEN" ]; then
  if [ "$KEEP_AWAKE" -eq 1 ]; then
    sprite-env keep-awake --release >/dev/null 2>&1
  else
    sprite-env curl -X DELETE "/v1/tasks/$TASK" >/dev/null 2>&1
  fi
  rm -f "$GENFILE" "$OWNERFILE"
fi
`, GenFile, TaskName, deadlineEpoch, idleSession, watchSession, OwnerFile, yield, int(ownerStaleAfter.Seconds()))
}

// Start launches the heartbeat detached on the sprite, so it outlives both the
// local sp process and this machine's connection to the sprite.
//
// The local side is a sprite-exec process detached from the terminal (same
// pattern as the keep-warm sentinel: Setpgid + released so a terminal SIGHUP
// doesn't reach it). That alone was not enough: the guest ends an exec's
// processes when its client goes away, so a loop run inside the exec held the
// sprite only while this laptop stayed awake and online -- a "48h" hold ended
// the first time the lid closed. Measured: a loop's last write was the second
// its local client was killed. The exec now only starts the loop under
// setsid/nohup and returns.
func Start(opts Options) error {
	var deadline int64
	if opts.For > 0 {
		deadline = time.Now().Add(opts.For).Unix()
	}
	script := Script(deadline, opts.IdleSession, opts.WatchSession)

	// Built through BuildExecArgs rather than by hand, for --no-stdin. This
	// exec has no stdin and never did, but the CLI reads a stdin that is not a
	// terminal as piped input and switches its own reconnection off — which it
	// did here, to the one exec that has to survive the longest. A few seconds
	// of packet loss ended the hold, nothing printed (the process is detached
	// with no streams), and the sprite was free to idle-pause for the rest of
	// the session.
	args := sprite.NewClient(opts.Org).BuildExecArgs(sprite.ExecOptions{
		Sprite:  opts.Sprite,
		Command: DetachedCommand(script),
	})

	c := exec.Command("sprite", args...)
	c.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	c.Stdin, c.Stdout, c.Stderr = nil, nil, nil
	if err := c.Start(); err != nil {
		return fmt.Errorf("starting keepalive sentinel: %w", err)
	}
	return c.Process.Release()
}

// DetachedCommand returns the argv that starts script in the background in a
// session of its own and exits at once, leaving script running after the
// caller -- and the exec that ran it -- are gone. script travels as a
// positional argument rather than inside the command string, so it needs no
// quoting of its own.
func DetachedCommand(script string) []string {
	return []string{"sh", "-c", `setsid nohup sh -c "$1" >/dev/null 2>&1 </dev/null &`, "sh", script}
}

// Stop releases the hold: clearing the generation file makes any
// running heartbeat exit on its next tick (within ~15s), and the hold is released
// immediately so the sprite can idle-pause right away. Best-effort; errors are
// ignored. Note this deliberately does not kill anything — see GenFile.
//
// Both release paths are tried rather than probing the guest first: each fails
// harmlessly on the guest it doesn't apply to (keep-awake on classic guests,
// the Tasks API on Sprites 2), and this way Stop stays one exec.
func Stop(client *sprite.Client, spriteName, org string) {
	script := fmt.Sprintf(
		"rm -f '%[1]s' '%[3]s'; sprite-env keep-awake --release >/dev/null 2>&1; sprite-env curl -X DELETE /v1/tasks/%[2]s >/dev/null 2>&1; true",
		GenFile, TaskName, OwnerFile,
	)
	client.Exec(sprite.ExecOptions{
		Sprite:  spriteName,
		Org:     org,
		Command: DetachedCommand(script),
	})
}
