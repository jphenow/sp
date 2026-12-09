package keepalive

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestDetachedCommandOutlivesCaller checks that the command returns at once and
// the script keeps running after it, with its own quoting intact.
func TestDetachedCommandOutlivesCaller(t *testing.T) {
	if _, err := exec.LookPath("setsid"); err != nil {
		t.Skip("setsid not installed")
	}
	out := filepath.Join(t.TempDir(), "done")
	argv := DetachedCommand(`sleep 1; echo "it's still here" > '` + out + `'`)

	start := time.Now()
	if err := exec.Command(argv[0], argv[1:]...).Run(); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("command waited %s for the script; want it to return at once", took)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(out); err == nil && string(b) == "it's still here\n" {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("script did not run to completion after the command returned")
}

// TestScriptPicksHoldForGuest runs the hold loop end to end against a stand-in
// guest and checks it uses keep-awake where the guest has it (Sprites 2) and
// the Tasks API where it doesn't (classic), renewing each tick and releasing
// the same way on exit.
//
// A Tasks-only loop once ran on Sprites 2 guests, failed every beat without a
// word, and let the sprite sleep with a hold supposedly running.
func TestScriptPicksHoldForGuest(t *testing.T) {
	for _, tc := range []struct {
		name           string
		keepAwake      bool
		renew, release string
		unwanted       string
	}{
		{"sprites 2", true, "keep-awake --for 2m", "keep-awake --release", "curl"},
		{"classic", false, "curl -X PUT /v1/tasks/" + TaskName, "curl -X DELETE /v1/tasks/" + TaskName, "keep-awake --"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := runScriptToExit(t, tc.keepAwake)
			if !strings.Contains(calls, tc.renew) {
				t.Errorf("no renewal %q; guest calls:\n%s", tc.renew, calls)
			}
			lines := strings.Split(strings.TrimSpace(calls), "\n")
			if last := lines[len(lines)-1]; !strings.HasPrefix(last, tc.release) {
				t.Errorf("last call = %q, want release %q; guest calls:\n%s", last, tc.release, calls)
			}
			if strings.Contains(calls, tc.unwanted) {
				t.Errorf("used the other guest's hold (%q); guest calls:\n%s", tc.unwanted, calls)
			}
		})
	}
}

// runScriptToExit runs Script tied to a watched tmux session that exists on
// the first tick and is gone after, so the loop runs a few ticks and then
// exits through its release path. sprite-env, tmux and sleep are stand-ins;
// sprite-env answers `keep-awake status` according to keepAwake. It returns
// the sprite-env calls the loop made, one per line.
func runScriptToExit(t *testing.T, keepAwake bool) string {
	t.Helper()
	h := newHoldEnv(t, keepAwake, false)
	return h.run(t, Script(0, "", "sess"))
}

// holdEnv is a stand-in sprite for running Script: a temp dir with stub
// sprite-env, tmux and sleep on PATH, and the hold's GenFile and OwnerFile
// moved out of the real /tmp. sprite-env logs every call except the
// `keep-awake status` probe; tmux reports the watched session present on the
// first call and gone after.
type holdEnv struct {
	dir, bin, log, gen, owner string
}

// newHoldEnv builds a holdEnv. keepAwake picks the guest the probe reports
// (Sprites 2 when true). clearGenOnSleep makes the sleep stub delete the gen
// file, as --stop does, which ends a loop that has no session to watch after
// its first tick.
func newHoldEnv(t *testing.T, keepAwake, clearGenOnSleep bool) *holdEnv {
	t.Helper()
	dir := t.TempDir()
	h := &holdEnv{
		dir:   dir,
		bin:   filepath.Join(dir, "bin"),
		log:   filepath.Join(dir, "calls"),
		gen:   filepath.Join(dir, "gen"),
		owner: filepath.Join(dir, "owner"),
	}
	seen := filepath.Join(dir, "seen")
	if err := os.MkdirAll(h.bin, 0o755); err != nil {
		t.Fatal(err)
	}
	status := "1"
	if keepAwake {
		status = "0"
	}
	sleep := "#!/bin/sh\n"
	if clearGenOnSleep {
		sleep += "rm -f " + h.gen + "\n"
	}
	stubs := map[string]string{
		"sprite-env": "#!/bin/sh\n[ \"$1 $2\" = 'keep-awake status' ] && exit " + status + "\necho \"$*\" >> " + h.log + "\n",
		"tmux":       "#!/bin/sh\n[ -e " + seen + " ] && exit 1\ntouch " + seen + "\n",
		"sleep":      sleep,
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(h.bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// seedOwner writes the GenFile and OwnerFile a running hold would leave:
// owned by gen, with the given deadline (0 = none) and last beat.
func (h *holdEnv) seedOwner(t *testing.T, gen string, deadline, beat int64) {
	t.Helper()
	if err := os.WriteFile(h.gen, []byte(gen+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	line := fmt.Sprintf("%s %d %d\n", gen, deadline, beat)
	if err := os.WriteFile(h.owner, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
}

// run runs script to completion in the stand-in sprite and returns the
// sprite-env calls it made, one per line ("" if none).
func (h *holdEnv) run(t *testing.T, script string) string {
	t.Helper()
	script = strings.ReplaceAll(script, GenFile, h.gen)
	script = strings.ReplaceAll(script, OwnerFile, h.owner)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	c.Env = append(os.Environ(), "PATH="+h.bin+":"+os.Getenv("PATH"))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("loop failed: %v\n%s", err, out)
	}
	calls, err := os.ReadFile(h.log)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(calls)
}

// readFile returns path's contents, or "" if it does not exist.
func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestSessionHoldYieldsToLongerHold checks that a session hold started while
// a live, longer hold runs leaves it alone: no claim, no renewal and, above
// all, no release. A session hold that took over a five-day `sp keepalive`
// released it when the session ended and let the sprite sleep days early.
func TestSessionHoldYieldsToLongerHold(t *testing.T) {
	now := time.Now().Unix()
	for _, tc := range []struct {
		name     string
		deadline int64
		script   string
	}{
		{"later deadline, watched session", now + 5*24*3600, Script(now+8*3600, "", "sess")},
		{"no deadline, watched session", 0, Script(now+8*3600, "", "sess")},
		{"later deadline, keep-warm", now + 5*24*3600, Script(now+3600, "sess", "")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldEnv(t, true, false)
			h.seedOwner(t, "long-1", tc.deadline, now)
			wantGen, wantOwner := readFile(t, h.gen), readFile(t, h.owner)

			if calls := h.run(t, tc.script); calls != "" {
				t.Errorf("yielding hold called the guest:\n%s", calls)
			}
			if got := readFile(t, h.gen); got != wantGen {
				t.Errorf("gen file = %q, want the running hold's %q", got, wantGen)
			}
			if got := readFile(t, h.owner); got != wantOwner {
				t.Errorf("owner file = %q, want the running hold's %q", got, wantOwner)
			}
		})
	}
}

// TestSessionHoldTakesOverShorterOrDeadHold checks the cases where a session
// hold must still take over: the running hold ends sooner, its beat is stale
// (the loop died, or the sprite cold-restarted and /tmp outlived it), or the
// owner file belongs to a different generation than GenFile.
func TestSessionHoldTakesOverShorterOrDeadHold(t *testing.T) {
	now := time.Now().Unix()
	for _, tc := range []struct {
		name           string
		gen, ownerGen  string
		deadline, beat int64
	}{
		{"shorter deadline", "short-1", "short-1", now + 3600, now},
		{"stale beat", "dead-1", "dead-1", 0, now - 120},
		{"owner file from another generation", "new-1", "old-1", 0, now},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHoldEnv(t, true, false)
			h.seedOwner(t, tc.ownerGen, tc.deadline, tc.beat)
			if err := os.WriteFile(h.gen, []byte(tc.gen+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}

			calls := h.run(t, Script(now+8*3600, "", "sess"))
			if !strings.Contains(calls, "keep-awake --for 2m") {
				t.Errorf("session hold did not take over; guest calls:\n%q", calls)
			}
			if !strings.Contains(calls, "keep-awake --release") {
				t.Errorf("session hold did not release on session end; guest calls:\n%q", calls)
			}
			if got := readFile(t, h.gen) + readFile(t, h.owner); got != "" {
				t.Errorf("hold files left after release: %q", got)
			}
		})
	}
}

// TestExplicitHoldTakesOverLongerHold checks that a hold with no session --
// `sp keepalive --for X` -- still replaces a live hold that runs longer: it is
// a deliberate request, unlike the session hold every connect starts.
func TestExplicitHoldTakesOverLongerHold(t *testing.T) {
	now := time.Now().Unix()
	deadline := now + 600
	// No session to watch, so end the loop after its first tick by clearing
	// the gen file, as --stop would.
	h := newHoldEnv(t, true, true)
	h.seedOwner(t, "long-1", 0, now)

	calls := h.run(t, Script(deadline, "", ""))
	if !strings.Contains(calls, "keep-awake --for 2m") {
		t.Fatalf("explicit hold did not take over; guest calls:\n%q", calls)
	}
	fields := strings.Fields(readFile(t, h.owner))
	if len(fields) != 3 || fields[0] == "long-1" || fields[1] != fmt.Sprint(deadline) {
		t.Errorf("owner file = %q, want the explicit hold's generation and deadline %d", fields, deadline)
	}
}
