package sprite

import (
	"encoding/json"
	"testing"
)

// TestListParsesEveryAutoIdleForm checks that a sprite list parses whichever
// form auto_idle takes. A Sprites 2 sprite set to suspend sends a string, and
// a bool-typed field once made the whole list fail on it.
func TestListParsesEveryAutoIdleForm(t *testing.T) {
	body := `{"sprites":[
		{"name":"a","config":{"auto_idle":true}},
		{"name":"b","config":{"auto_idle":"suspend","idle_timeout_ms":900000}},
		{"name":"c","config":{"auto_idle":"warm"}},
		{"name":"d","config":{}}
	]}`
	var list ListResponse
	if err := json.Unmarshal([]byte(body), &list); err != nil {
		t.Fatalf("parsing list: %v", err)
	}
	if len(list.Sprites) != 4 {
		t.Fatalf("got %d sprites, want 4", len(list.Sprites))
	}
	if got := list.Sprites[1].Config.IdleTimeoutMS; got == nil || *got != 900000 {
		t.Fatalf("idle_timeout_ms alongside a string auto_idle = %v, want 900000", got)
	}
}
