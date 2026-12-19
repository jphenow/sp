// Package relay puts sprites' web services behind plain host:port addresses on
// a machine that stays awake.
//
// A client that knows nothing about sprites -- T3 Code's phone app is the case
// this exists for -- cannot wake one. Its only door is the sprite's URL, which
// wants an org login the app cannot complete, and the tailnet cannot help,
// because a tailnet peer that isn't running doesn't answer. The relay is that
// door's doorman: it holds a Sprites credential, so a request through it
// passes the edge, and a request through the edge is what wakes a sprite.
// Connecting is the wake.
//
// The credential travels as X-Sprite-Authorization rather than Authorization,
// because the application has an Authorization of its own (T3 sends its
// session token there). Overwriting it hands T3 a request with no credential
// at all. The edge honours the separate header only for organizations with
// the target_header_routing feature on; without it the edge answers 302.
//
// The same feature lets the relay name the service in X-Sprite-Target rather
// than in Host. That is what keeps the client's own Host on the request, which
// T3 needs: it checks each login against the address the client used.
package relay

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// Service is the sprite service the relay forwards to. It is fixed
	// because the relay's credential is minted for it and nothing else.
	Service = "sp-t3"

	// wakeTimeout bounds how long one request waits for a sprite to wake.
	// It asks again after wakeFirstDelay, doubling up to wakeMaxDelay: a
	// warm sprite answers within a couple of seconds, so the early retries
	// are close together, and a cold one within a few more.
	wakeTimeout    = 30 * time.Second
	wakeFirstDelay = 500 * time.Millisecond
	wakeMaxDelay   = 2 * time.Second

	// maxReplayBody is the largest request body the relay holds on to so it
	// can resend the request while a sprite wakes. T3's API requests are far
	// smaller; anything larger is sent once, as it arrives, rather than
	// buffered without bound.
	maxReplayBody = 64 << 10
)

// Route maps a port on the relay to a sprite.
type Route struct {
	Port   int
	Sprite string
}

// ParseRoutes reads one route per line, "<port> <sprite>", skipping blank lines
// and # comments. A port used twice is an error rather than last-one-wins,
// since either reading of it would silently send a phone to the wrong sprite.
func ParseRoutes(r io.Reader) ([]Route, error) {
	var routes []Route
	seen := map[int]bool{}
	sc := bufio.NewScanner(r)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return nil, fmt.Errorf("line %d: want \"<port> <sprite>\", got %q", n, line)
		}
		port, err := strconv.Atoi(fields[0])
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("line %d: %q is not a port", n, fields[0])
		}
		if seen[port] {
			return nil, fmt.Errorf("line %d: port %d is used twice", n, port)
		}
		seen[port] = true
		routes = append(routes, Route{Port: port, Sprite: fields[1]})
	}
	return routes, sc.Err()
}

// Address returns the URL a client should use to reach sprite through the
// relay at host, or "" when no route serves that sprite.
func Address(host string, routes []Route, sprite string) string {
	for _, rt := range routes {
		if rt.Sprite == sprite {
			return "http://" + net.JoinHostPort(host, strconv.Itoa(rt.Port))
		}
	}
	return ""
}

// ServiceURL returns the edge address of the relayed service on a sprite.
func ServiceURL(sprite, org string) *url.URL {
	return &url.URL{
		Scheme: "https",
		Host:   Service + "--" + sprite + "--default--" + org + ".sprites.app",
	}
}

// targetHeader returns the X-Sprite-Target value naming target's service: its
// edge hostname without the edge's own domain.
func targetHeader(target *url.URL) string {
	return strings.TrimSuffix(target.Hostname(), ".sprites.app")
}

// clientScheme returns the scheme the client used to reach the relay.
func clientScheme(r *http.Request) string {
	if r.TLS != nil {
		return "https"
	}
	return "http"
}

// Handler returns a reverse proxy to target that carries token as the Sprites
// credential and waits out a sprite's wake rather than passing its 503 on.
//
// transport is the round tripper used to reach the edge; nil means the
// default. Tests pass their own.
func Handler(target *url.URL, token string, transport http.RoundTripper) http.Handler {
	return handler(target, token, transport, wakeTimings{wakeTimeout, wakeFirstDelay, wakeMaxDelay})
}

// wakeTimings is how long a request waits for a sprite to wake in all
// (timeout), how long it waits before asking again the first time (first),
// and the longest wait between asks as that doubles (max).
type wakeTimings struct {
	timeout, first, max time.Duration
}

// handler is Handler with the wake timings exposed, so tests can wait out a
// wake in milliseconds.
func handler(target *url.URL, token string, transport http.RoundTripper, wake wakeTimings) http.Handler {
	if transport == nil {
		transport = http.DefaultTransport
	}
	spriteTarget := targetHeader(target)
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			// SetURL points the connection at the edge. It also points Host
			// there, which is put back below: the edge routes on
			// X-Sprite-Target instead, so Host can stay the one the client
			// dialed.
			r.SetURL(target)
			// The application has to see the address the client used. T3
			// binds each login to the URL the client signed for, and checks
			// that against the request it receives; with the edge's name in
			// Host, every login through the relay was refused as an invalid
			// credential.
			r.Out.Host = r.In.Host
			// The scheme is part of that address too. The relay listens on
			// plain http, but the edge is reached over https, and without
			// this the edge tells the application the client used https. T3
			// then expects every login to be signed for https:// and refuses
			// the http:// one the client actually signed.
			r.Out.Header.Set("X-Forwarded-Proto", clientScheme(r.In))
			// A client choosing its own target would let anyone who can reach
			// the relay spend its credential on any sprite the credential
			// covers. Only the relay's routes decide where a request goes, so
			// whatever the client sent is replaced, never passed on.
			r.Out.Header.Set("X-Sprite-Target", spriteTarget)
			r.Out.Header.Set("X-Sprite-Authorization", "Bearer "+token)
		},
		Transport: &wakeRetry{next: transport, wakeTimings: wake},
	}
}

// wakeRetry retries a request the edge answered with 503, which is what it
// says while a sprite is waking. Without it, the first request after a sprite
// sleeps fails, and a phone shows a failed attempt every time it reconnects.
//
// 503 is not the only answer a waking sprite gives. While it boots, the edge
// can also answer 502 or 504, or the connection can fail outright, and T3's
// phone app showed each of those as an error and a reconnect loop. Those are
// retried too, but only for requests that cannot change anything (see
// stillWaking), since unlike the edge's 503 they do not prove the request
// never reached the application.
//
// It sits in the transport because that is the last point before the proxy
// writes anything to the client: every retry happens before a byte of the
// response, a WebSocket upgrade's included, has gone out.
type wakeRetry struct {
	next http.RoundTripper
	wakeTimings
}

// RoundTrip sends req, resending it while the edge reports the sprite waking
// and the request is safe to send twice.
//
// A body is held in memory so it can be sent again, up to maxReplayBody. A
// larger one is sent once, as it arrives, and its request is not retried.
func (w *wakeRetry) RoundTrip(req *http.Request) (*http.Response, error) {
	replay := true
	var buf []byte
	if req.Body != nil && req.Body != http.NoBody {
		if req.ContentLength > maxReplayBody {
			replay = false
		} else {
			b, whole, err := bufferBody(req.Body)
			if err != nil {
				return nil, err
			}
			if whole != nil {
				replay = false
				req = withBody(req, whole)
			} else {
				buf = b
			}
		}
	}

	start := time.Now()
	delay := w.first
	for tries := 1; ; tries++ {
		attempt := req
		if buf != nil {
			attempt = withBody(req, io.NopCloser(bytes.NewReader(buf)))
		}
		resp, err := w.next.RoundTrip(attempt)
		left := w.timeout - time.Since(start)
		if !replay || left <= 0 || !stillWaking(req, resp, err) {
			if tries > 1 && err == nil && !wakingStatus(resp.StatusCode) {
				log.Printf("%s woke after %s", req.URL.Host, time.Since(start).Round(100*time.Millisecond))
			}
			return resp, err
		}
		if resp != nil {
			resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(min(delay, left)):
		}
		delay = min(2*delay, w.max)
	}
}

// stillWaking reports whether an attempt failed the way a request to a
// waking sprite fails, and sending it again is safe.
//
// The edge's 503 means the request went no further than the edge, so any
// request may be resent. A 502, a 504 or a failed round trip may come after
// the application has seen the request, so only a request that cannot change
// anything is resent -- except a failure to connect at all, which proves the
// request was never sent.
func stillWaking(req *http.Request, resp *http.Response, err error) bool {
	safe := req.Method == http.MethodGet || req.Method == http.MethodHead || req.Method == http.MethodOptions
	if err != nil {
		var op *net.OpError
		return safe || (errors.As(err, &op) && op.Op == "dial")
	}
	switch resp.StatusCode {
	case http.StatusServiceUnavailable:
		return true
	case http.StatusBadGateway, http.StatusGatewayTimeout:
		return safe
	}
	return false
}

// wakingStatus reports whether code is one a sprite's edge answers with
// while the sprite wakes.
func wakingStatus(code int) bool {
	return code == http.StatusBadGateway || code == http.StatusServiceUnavailable || code == http.StatusGatewayTimeout
}

// bufferBody reads body into memory so it can be sent more than once. A body
// of up to maxReplayBody comes back as buf, with body closed. A larger one
// comes back as whole: a reader that yields what was read and then the rest
// of body, for sending once.
func bufferBody(body io.ReadCloser) (buf []byte, whole io.ReadCloser, err error) {
	b, err := io.ReadAll(io.LimitReader(body, maxReplayBody+1))
	if err != nil {
		body.Close()
		return nil, nil, err
	}
	if len(b) > maxReplayBody {
		return nil, struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), body), body}, nil
	}
	body.Close()
	return b, nil, nil
}

// withBody returns a copy of req that sends body, leaving req as it was, as
// a RoundTripper must.
func withBody(req *http.Request, body io.ReadCloser) *http.Request {
	out := req.Clone(req.Context())
	out.Body = body
	return out
}

// Serve listens on bind at every route's port and relays each to its sprite
// until ctx ends or a listener fails.
//
// bind should be the relay's tailnet address. Listening everywhere would hand
// every sprite to every device on the local network with no credential at
// all, which is the opposite of the point.
func Serve(ctx context.Context, bind, org, token string, routes []Route) error {
	if len(routes) == 0 {
		return errors.New("no routes to serve")
	}
	errc := make(chan error, len(routes))
	var servers []*http.Server
	for _, rt := range routes {
		ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(rt.Port)))
		if err != nil {
			for _, s := range servers {
				s.Close()
			}
			return err
		}
		target := ServiceURL(rt.Sprite, org)
		srv := &http.Server{Handler: Handler(target, token, nil), ReadHeaderTimeout: 30 * time.Second}
		servers = append(servers, srv)
		log.Printf("%s -> %s", ln.Addr(), target.Host)
		go func() { errc <- srv.Serve(ln) }()
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-errc:
	}
	for _, s := range servers {
		s.Close()
	}
	return err
}
