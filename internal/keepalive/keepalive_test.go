package keepalive

import (
	"context"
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
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	log := filepath.Join(dir, "calls")
	seen := filepath.Join(dir, "seen")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	status := "1"
	if keepAwake {
		status = "0"
	}
	stubs := map[string]string{
		"sprite-env": "#!/bin/sh\n[ \"$1 $2\" = 'keep-awake status' ] && exit " + status + "\necho \"$*\" >> " + log + "\n",
		"tmux":       "#!/bin/sh\n[ -e " + seen + " ] && exit 1\ntouch " + seen + "\n",
		"sleep":      "#!/bin/sh\n",
	}
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// Keep the generation file out of the real /tmp.
	script := strings.ReplaceAll(Script(0, "", "sess"), GenFile, filepath.Join(dir, "gen"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	c := exec.CommandContext(ctx, "/bin/sh", "-c", script)
	c.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("loop failed: %v\n%s", err, out)
	}

	calls, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return string(calls)
}
