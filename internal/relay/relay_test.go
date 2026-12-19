package relay

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestParseRoutes checks the list format and the mistakes it refuses rather
// than guesses at.
func TestParseRoutes(t *testing.T) {
	routes, err := ParseRoutes(strings.NewReader("# comment\n\n8899 gh-a\n  8900   gh-b  \n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0] != (Route{8899, "gh-a"}) || routes[1] != (Route{8900, "gh-b"}) {
		t.Fatalf("got %+v", routes)
	}

	for name, in := range map[string]string{
		"port used twice": "8899 gh-a\n8899 gh-b\n",
		"not a port":      "http gh-a\n",
		"port too large":  "70000 gh-a\n",
		"missing sprite":  "8899\n",
		"extra field":     "8899 gh-a gh-b\n",
	} {
		if _, err := ParseRoutes(strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted %q", name, in)
		}
	}
}

// TestAddress checks the lookup sp t3 pair uses to hand out a sprite's relay
// address.
func TestAddress(t *testing.T) {
	routes := []Route{{8899, "gh-a"}, {8900, "gh-b"}}
	if got := Address("daggett.example.ts.net", routes, "gh-b"); got != "http://daggett.example.ts.net:8900" {
		t.Errorf("got %q", got)
	}
	if got := Address("daggett.example.ts.net", routes, "gh-c"); got != "" {
		t.Errorf("unlisted sprite: got %q, want \"\"", got)
	}
}

// TestHandlerHeaders checks what reaches the edge: the relay's credential in
// its own header, the application's Authorization untouched, the Host and
// scheme the client dialed, and the relay's target in place of any the client
// chose.
func TestHandlerHeaders(t *testing.T) {
	var got http.Header
	var gotHost string
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, gotHost = r.Header.Clone(), r.Host
	}))
	defer edge.Close()
	target, _ := url.Parse(edge.URL)

	relay := httptest.NewServer(Handler(target, "relay-token", nil))
	defer relay.Close()

	req, _ := http.NewRequest("GET", relay.URL+"/api", nil)
	req.Header.Set("Authorization", "Bearer app-token")
	req.Header.Set("X-Sprite-Authorization", "Bearer forged")
	req.Header.Set("X-Sprite-Target", "sp-t3--someone-else--default--org")
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if v := got.Get("Authorization"); v != "Bearer app-token" {
		t.Errorf("application Authorization = %q, want it untouched", v)
	}
	if v := got.Get("X-Sprite-Authorization"); v != "Bearer relay-token" {
		t.Errorf("X-Sprite-Authorization = %q, want the relay's own", v)
	}
	if v := got.Get("X-Sprite-Target"); v != targetHeader(target) {
		t.Errorf("X-Sprite-Target = %q, want the relay's own %q", v, targetHeader(target))
	}
	if v := got.Get("X-Forwarded-Proto"); v != "http" {
		t.Errorf("X-Forwarded-Proto = %q, want the scheme the client used, \"http\"", v)
	}
	if want := strings.TrimPrefix(relay.URL, "http://"); gotHost != want {
		t.Errorf("Host = %q, want the one the client dialed, %q", gotHost, want)
	}
}

// TestTargetHeader checks that a route's target names the service the way the
// edge expects: the service, sprite, cluster and org, without the domain.
func TestTargetHeader(t *testing.T) {
	got := targetHeader(ServiceURL("my-sprite", "my-org"))
	if want := "sp-t3--my-sprite--default--my-org"; got != want {
		t.Errorf("targetHeader = %q, want %q", got, want)
	}
}

// fastWake is wake timings that let a test wait out a wake in milliseconds.
var fastWake = wakeTimings{timeout: 5 * time.Second, first: 5 * time.Millisecond, max: 20 * time.Millisecond}

// TestWakeRetry checks which answers from a waking sprite are waited out and
// for which requests: the edge's 503 for anything whose body can be sent
// again, 502 and 504 only for reads, and a request whose body was too large
// to hold is never sent twice.
func TestWakeRetry(t *testing.T) {
	var hits, fails, failWith atomic.Int32
	var lastBody atomic.Value
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastBody.Store(string(body))
		if hits.Add(1) <= fails.Load() {
			w.WriteHeader(int(failWith.Load()))
			return
		}
		io.WriteString(w, "awake")
	}))
	defer edge.Close()
	target, _ := url.Parse(edge.URL)

	relay := httptest.NewServer(handler(target, "tok", nil, fastWake))
	defer relay.Close()

	big := strings.Repeat("x", maxReplayBody+1)
	for _, tc := range []struct {
		name       string
		method     string
		body       string
		failWith   int
		fails      int
		wantStatus int
		wantHits   int
	}{
		{"read waits out 503", "GET", "", 503, 2, 200, 3},
		{"read waits out 502", "GET", "", 502, 3, 200, 4},
		{"read waits out 504", "GET", "", 504, 1, 200, 2},
		{"write is resent with its body on 503", "POST", "do it", 503, 2, 200, 3},
		{"write is not resent on 502", "POST", "do it once", 502, 2, 502, 1},
		{"write too large to hold is not resent", "POST", big, 503, 2, 503, 1},
		{"other errors are passed straight back", "GET", "", 500, 2, 500, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hits.Store(0)
			fails.Store(int32(tc.fails))
			failWith.Store(int32(tc.failWith))
			req, _ := http.NewRequest(tc.method, relay.URL, strings.NewReader(tc.body))
			if tc.body == "" {
				req.Body = http.NoBody
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != tc.wantStatus || hits.Load() != int32(tc.wantHits) {
				t.Fatalf("status %d after %d edge requests; want %d after %d",
					resp.StatusCode, hits.Load(), tc.wantStatus, tc.wantHits)
			}
			if got := lastBody.Load().(string); got != tc.body {
				t.Errorf("edge got a %d-byte body on the last attempt, want the %d bytes sent", len(got), len(tc.body))
			}
		})
	}
}

// TestWakeRetryGivesUp checks that a sprite that never wakes costs a request
// the wake budget and no more, and the client gets the edge's last answer.
func TestWakeRetryGivesUp(t *testing.T) {
	var hits atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer edge.Close()
	target, _ := url.Parse(edge.URL)

	wake := wakeTimings{timeout: 200 * time.Millisecond, first: 10 * time.Millisecond, max: 40 * time.Millisecond}
	relay := httptest.NewServer(handler(target, "tok", nil, wake))
	defer relay.Close()

	start := time.Now()
	resp, err := http.Get(relay.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	took := time.Since(start)
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status %d, want the edge's 502", resp.StatusCode)
	}
	if took < wake.timeout || took > wake.timeout+time.Second {
		t.Errorf("gave up after %s, want just past the %s budget", took, wake.timeout)
	}
	if hits.Load() < 3 {
		t.Errorf("asked the edge %d times in %s, want it to keep asking", hits.Load(), took)
	}
}

// TestWakeRetryConnectFailure checks that a request -- a write included,
// since a failed connect proves nothing was sent -- waits out an edge that
// refuses connections for a while, then reaches it with its body intact.
func TestWakeRetryConnectFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	got := make(chan string, 1)
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- string(body)
		io.WriteString(w, "awake")
	})}
	defer srv.Close()
	go func() {
		time.Sleep(100 * time.Millisecond)
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return
		}
		srv.Serve(ln)
	}()

	relay := httptest.NewServer(handler(&url.URL{Scheme: "http", Host: addr}, "tok", nil, fastWake))
	defer relay.Close()

	resp, err := http.Post(relay.URL, "text/plain", strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status %d, want 200 once the edge accepts connections", resp.StatusCode)
	}
	if body := <-got; body != "hello" {
		t.Errorf("edge got body %q, want \"hello\"", body)
	}
}

// TestWebSocketPassesThrough checks that a protocol upgrade -- T3's session
// runs over a WebSocket -- survives the relay in both directions.
//
// The edge first answers the handshake as a waking sprite can, with a 502, so
// this also checks that the relay retries the handshake before anything
// reaches the client: the client sees only the 101.
func TestWebSocketPassesThrough(t *testing.T) {
	var hits atomic.Int32
	edge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if r.Header.Get("Upgrade") != "test-proto" {
			http.Error(w, "upgrade required", http.StatusUpgradeRequired)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: test-proto\r\n\r\n")
		rw.Flush()
		line, _ := rw.ReadString('\n')
		rw.WriteString("echo " + line)
		rw.Flush()
	}))
	defer edge.Close()
	target, _ := url.Parse(edge.URL)
	relay := httptest.NewServer(handler(target, "tok", nil, fastWake))
	defer relay.Close()

	conn, err := net.Dial("tcp", strings.TrimPrefix(relay.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: relay\r\nConnection: Upgrade\r\nUpgrade: test-proto\r\n\r\n")

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d, want 101", resp.StatusCode)
	}
	io.WriteString(conn, "ping\n")
	if line, _ := br.ReadString('\n'); line != "echo ping\n" {
		t.Fatalf("after upgrade got %q, want \"echo ping\\n\"", line)
	}
}
