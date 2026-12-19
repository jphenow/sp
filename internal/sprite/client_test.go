package sprite

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestBuildExecArgsStdin covers the stdin declaration. Leaving it off made the
// CLI treat sp's /dev/null stdin as piped input, which disabled its
// reconnection and turned any blip during setup into a failed task.
func TestBuildExecArgsStdin(t *testing.T) {
	c := &Client{}

	t.Run("a non-TTY exec declares it wants no stdin", func(t *testing.T) {
		args := c.BuildExecArgs(ExecOptions{Sprite: "blue", Command: []string{"true"}})
		if !slices.Contains(args, "--no-stdin") {
			t.Fatalf("missing --no-stdin: %v", args)
		}
	})

	t.Run("a TTY exec does not, because the CLI rejects the pair", func(t *testing.T) {
		args := c.BuildExecArgs(ExecOptions{Sprite: "blue", TTY: true, Command: []string{"bash"}})
		if slices.Contains(args, "--no-stdin") {
			t.Fatalf("--no-stdin is not supported with --tty: %v", args)
		}
	})
}

// TestSetIdleTimeoutUnsupported covers a sprite that has no such setting. The
// API answers with an NDJSON error event inside an exit-0 response, and the
// distinction matters: sp warns about a refusal it might fix, and says nothing
// about a sprite that was never going to accept the call.
func TestSetIdleTimeoutUnsupported(t *testing.T) {
	dir := t.TempDir()
	body := `{"error":{"code":"not_provider_sprite","details":{"id":"s"},` +
		`"message":"This operation requires a provider-backed sprite."},"type":"error"}`
	script := "#!/bin/sh\ncat <<'JSON'\n" + body + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(dir, "sprite"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	err := NewClient("").SetIdleTimeout("s", 15*time.Minute)
	if !errors.Is(err, ErrIdleTimeoutUnsupported) {
		t.Fatalf("SetIdleTimeout = %v, want ErrIdleTimeoutUnsupported", err)
	}
}

// TestListPageRetriesUnavailable checks that a page the API answers with
// nothing, or with a bare error, is asked for again, and that an answer which
// never improves is reported as what the API said.
func TestListPageRetriesUnavailable(t *testing.T) {
	defer func(c func(...string) ([]byte, error), d time.Duration) { listCapture, listRetryDelay = c, d }(listCapture, listRetryDelay)
	listRetryDelay = time.Millisecond

	var answers [][]byte
	calls := 0
	listCapture = func(...string) ([]byte, error) {
		calls++
		return answers[min(calls, len(answers))-1], nil
	}

	answers, calls = [][]byte{[]byte("service_unavailable"), []byte(""), []byte(`{"sprites":[]}`)}, 0
	if out, err := listPage([]string{"api", "/sprites"}); err != nil || string(out) != `{"sprites":[]}` || calls != 3 {
		t.Fatalf("got %q, %v after %d calls; want the listing after 3", out, err, calls)
	}

	answers, calls = [][]byte{[]byte("service_unavailable\n")}, 0
	_, err := listPage([]string{"api", "/sprites"})
	if err == nil || !strings.Contains(err.Error(), `"service_unavailable"`) || calls != listAttempts {
		t.Fatalf("got %v after %d calls; want the API's answer quoted after %d", err, calls, listAttempts)
	}
}
