package cmd

import (
	"strings"
	"testing"
)

// TestTermResetModesMouse checks that the reset turns off every mouse mode a
// session can turn on, 1002 in particular, since tmux uses it for mouse on.
func TestTermResetModesMouse(t *testing.T) {
	for _, mode := range []string{"1000", "1002", "1003", "1005", "1006", "1015"} {
		if !strings.Contains(termResetModes, "\033[?"+mode+"l") {
			t.Errorf("termResetModes does not turn off mouse mode %s", mode)
		}
	}
}
