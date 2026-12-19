package tunnel

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// startServe runs the tunnel's HTTP server in the background and returns a
// function that cancels it and asserts a clean shutdown.
func startServe(t *testing.T, sess *Session, cfg ServeConfig) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- sess.Serve(ctx, cfg) }()
	// cancel is idempotent, so a test that fails before calling stop still
	// tears the server down.
	t.Cleanup(cancel)
	return func() {
		t.Helper()
		cancel()
		select {
		case err := <-errCh:
			if err != nil {
				t.Errorf("Serve after cancel = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after the context was cancelled")
		}
	}
}

// openTunnel dials the fake homebase and starts serving the local web server
// over it.
func openTunnel(t *testing.T, web *fakeWebServer, token string) (*fakeHomebase, func()) {
	t.Helper()
	fh := newFakeHomebase(t, nil)
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{
		Gogen:     "gogen/abc1234",
		InstallID: "install-1",
		Hostname:  "laptop",
		OS:        "linux/amd64",
		Workspace: "/home/u/proj",
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return fh, startServe(t, sess, ServeConfig{WebPort: web.port(t), WebToken: token})
}

// TestServeProxiesRequestAndRewritesHeaders is the §2.2 header contract: the
// browser's credentials never cross the tunnel, the instance injects its own
// token, and Host/Origin are rewritten to the loopback web server.
func TestServeProxiesRequestAndRewritesHeaders(t *testing.T) {
	const token = "web-token-s3cret"
	web := newFakeWebServer(t, token)
	fh, stop := openTunnel(t, web, token)
	defer stop()

	stream := fh.openStream(t)
	resp := rawRequest(t, stream, "GET /api/ping HTTP/1.1\r\n"+
		"Host: abc123.homebase.example\r\n"+
		"Cookie: gogen_token=leaked-browser-cookie\r\n"+
		"Authorization: Bearer browser-junk\r\n"+
		"X-Gogen-Token: forged-by-the-relay\r\n"+
		"Origin: https://abc123.homebase.example\r\n"+
		"Accept-Encoding: gzip, deflate\r\n"+
		"Sec-WebSocket-Extensions: permessage-deflate; client_max_window_bits\r\n"+
		"\r\n")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %q, want 200", resp.Status)
	}
	if body := readBody(t, resp); body != "gogen:/api/ping" {
		t.Fatalf("body = %q, want %q", body, "gogen:/api/ping")
	}

	got := web.last(t)
	loopback := web.host(t)
	if got.Method != http.MethodGet || got.Path != "/api/ping" {
		t.Errorf("request = %s %s, want GET /api/ping", got.Method, got.Path)
	}
	if got.Host != loopback {
		t.Errorf("Host = %q, want %q", got.Host, loopback)
	}
	if origin := got.Headers.Get("Origin"); origin != "http://"+loopback {
		t.Errorf("Origin = %q, want %q", origin, "http://"+loopback)
	}
	if tokens := got.Headers.Values("X-Gogen-Token"); len(tokens) != 1 || tokens[0] != token {
		t.Errorf("X-Gogen-Token = %q, want exactly [%q]", tokens, token)
	}
	for _, header := range []string{"Cookie", "Authorization"} {
		if v := got.Headers.Get(header); v != "" {
			t.Errorf("%s = %q, want it stripped", header, v)
		}
	}
	if enc := got.Headers.Get("Accept-Encoding"); enc != "gzip, deflate" {
		t.Errorf("Accept-Encoding = %q, want it forwarded unchanged", enc)
	}
	if ext := got.Headers.Get("Sec-WebSocket-Extensions"); ext != "permessage-deflate; client_max_window_bits" {
		t.Errorf("Sec-WebSocket-Extensions = %q, want it forwarded unchanged", ext)
	}
}

// TestServeSecondRequestOnNewStream pins that each accepted stream is an
// independent proxied HTTP/1.1 connection.
func TestServeSecondRequestOnNewStream(t *testing.T) {
	const token = "web-token-s3cret"
	web := newFakeWebServer(t, token)
	fh, stop := openTunnel(t, web, token)
	defer stop()

	for _, path := range []string{"/first", "/second"} {
		stream := fh.openStream(t)
		resp := rawRequest(t, stream, "GET "+path+" HTTP/1.1\r\nHost: abc123.homebase.example\r\n\r\n")
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %q, want 200", path, resp.Status)
		}
		if body := readBody(t, resp); body != "gogen:"+path {
			t.Fatalf("%s: body = %q, want %q", path, body, "gogen:"+path)
		}
		if err := stream.Close(); err != nil {
			t.Fatalf("%s: close stream: %v", path, err)
		}
	}

	web.mu.Lock()
	arrived := len(web.requests)
	web.mu.Unlock()
	if arrived != 2 {
		t.Fatalf("web server saw %d requests, want 2", arrived)
	}
}

// TestServePassesWebSocketUpgradeThrough drives a real WebSocket — including
// permessage-deflate negotiation — through the 101 passthrough, the way /ws and
// /ws/editor reach the instance.
func TestServePassesWebSocketUpgradeThrough(t *testing.T) {
	const token = "web-token-s3cret"
	web := newFakeWebServer(t, token)
	fh, stop := openTunnel(t, web, token)
	defer stop()

	stream := fh.openStream(t)
	u, err := url.Parse("ws://abc123.homebase.example/ws")
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	header := http.Header{}
	header.Set("Origin", "https://abc123.homebase.example")
	header.Set("Cookie", "gogen_token=leaked-browser-cookie")
	header.Set("X-Gogen-Token", "forged-by-the-relay")

	// NetDial hands the dialer the tunnel stream instead of a TCP connection:
	// everything from the upgrade request on travels through the tunnel.
	dialer := websocket.Dialer{
		EnableCompression: true,
		NetDial: func(_, _ string) (net.Conn, error) {
			return stream, nil
		},
	}
	ws, resp, err := dialer.Dial(u.String(), header)
	if err != nil {
		status := ""
		if resp != nil {
			status = " (" + resp.Status + ")"
		}
		t.Fatalf("websocket handshake through the tunnel: %v%s", err, status)
	}
	defer ws.Close()

	got := web.lastWS(t)
	loopback := web.host(t)
	if got.Host != loopback {
		t.Errorf("upgrade Host = %q, want %q", got.Host, loopback)
	}
	if origin := got.Headers.Get("Origin"); origin != "http://"+loopback {
		t.Errorf("upgrade Origin = %q, want %q", origin, "http://"+loopback)
	}
	if tok := got.Headers.Get("X-Gogen-Token"); tok != token {
		t.Errorf("upgrade X-Gogen-Token = %q, want %q", tok, token)
	}
	if cookie := got.Headers.Get("Cookie"); cookie != "" {
		t.Errorf("upgrade Cookie = %q, want it stripped", cookie)
	}
	// The browser's compression negotiation has to survive the proxy, or every
	// /ws frame would travel uncompressed (§3.7).
	if ext := got.Headers.Get("Sec-WebSocket-Extensions"); !strings.Contains(ext, "permessage-deflate") {
		t.Errorf("upgrade Sec-WebSocket-Extensions = %q, want permessage-deflate forwarded", ext)
	}

	if err := ws.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write message: %v", err)
	}
	mt, data, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("read echo: %v", err)
	}
	if mt != websocket.TextMessage || string(data) != "echo:ping" {
		t.Fatalf("echo = %v %q, want text %q", mt, data, "echo:ping")
	}
}

// TestServeReturnsErrorWhenSessionDies pins that a tunnel that dies on its own
// is reported, so the caller can re-dial, rather than silently returning nil.
func TestServeReturnsErrorWhenSessionDies(t *testing.T) {
	const token = "web-token-s3cret"
	web := newFakeWebServer(t, token)
	fh := newFakeHomebase(t, nil)
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{InstallID: "install-1"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	errCh := make(chan error, 1)
	go func() {
		errCh <- sess.Serve(context.Background(), ServeConfig{WebPort: web.port(t), WebToken: token})
	}()

	// The homebase hangs up: the session ends and Serve must say so.
	homebase := fh.session(t)
	if err := homebase.Close(); err != nil {
		t.Fatalf("close homebase session: %v", err)
	}
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("Serve returned nil after the session died, want an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Serve did not return after the session died")
	}
}

// TestServeRejectsInvalidWebPort pins config validation before anything is
// served.
func TestServeRejectsInvalidWebPort(t *testing.T) {
	fh := newFakeHomebase(t, nil)
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	for _, port := range []int{0, -1, 70000} {
		if err := sess.Serve(context.Background(), ServeConfig{WebPort: port, WebToken: "t"}); err == nil {
			t.Fatalf("Serve with web port %d succeeded, want an error", port)
		}
	}
}

// dialAndServeWith dials the fake homebase and starts Serve with a custom
// config (the guard knobs), returning the homebase and a stop func the test
// must defer (cancelling and waiting for Serve before the fake homebase's
// session closes).
func dialAndServeWith(t *testing.T, web *fakeWebServer, cfg ServeConfig) (*fakeHomebase, func()) {
	t.Helper()
	fh := newFakeHomebase(t, nil)
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{InstallID: "install-1"})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	// Return the stop func so the test can `defer stop()`: a deferred stop runs
	// BEFORE t.Cleanup, i.e. before the fake homebase's session-close cleanup,
	// so Serve observes a clean ctx cancel rather than a session that died out
	// from under it.
	stop := startServe(t, sess, cfg)
	return fh, stop
}

// TestServeStreamGuardOverCap pins REVIEW_FINDINGS #3: the instance enforces its
// own per-tunnel stream cap. Past the cap an over-limit stream is answered with
// HTTP 429 while healthy streams keep being served.
func TestServeStreamGuardOverCap(t *testing.T) {
	const token = "web-token-s3cret"
	web := newFakeWebServer(t, token)
	fh, stop := dialAndServeWith(t, web, ServeConfig{WebPort: web.port(t), WebToken: token, MaxStreams: 2})
	defer stop()

	const req = "GET /hold HTTP/1.1\r\nHost: abc123.homebase.example\r\n\r\n"
	var held []net.Conn
	for i := 0; i < 2; i++ {
		stream := fh.openStream(t)
		resp := rawRequest(t, stream, req)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("stream %d: status = %q, want 200", i, resp.Status)
		}
		_ = readBody(t, resp)
		held = append(held, stream)
	}

	// Third stream exceeds the cap of 2.
	over := fh.openStream(t)
	resp := rawRequest(t, over, req)
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over-cap stream status = %q, want 429", resp.Status)
	}
	_ = readBody(t, resp)

	// A healthy stream is unaffected and serves another request.
	resp = rawRequest(t, held[0], req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("healthy stream after rejection: status = %q, want 200", resp.Status)
	}
	_ = readBody(t, resp)
}

// TestServeStreamIdleTimeout pins the idle half of the stream guard: a keep-alive
// stream that carries no traffic for the idle window is closed, while activity
// resets the window.
func TestServeStreamIdleTimeout(t *testing.T) {
	const token = "web-token-s3cret"
	const idle = 300 * time.Millisecond
	web := newFakeWebServer(t, token)
	fh, stop := dialAndServeWith(t, web, ServeConfig{
		WebPort:           web.port(t),
		WebToken:          token,
		StreamIdleTimeout: idle,
	})
	defer stop()

	const req = "GET /idle HTTP/1.1\r\nHost: abc123.homebase.example\r\n\r\n"
	stream := fh.openStream(t)
	resp := rawRequest(t, stream, req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %q, want 200", resp.Status)
	}
	_ = readBody(t, resp)

	// Still alive shortly after: keep-alive is working (so a later close is due
	// to the idle guard, not an immediate close).
	time.Sleep(idle / 3)
	resp = rawRequest(t, stream, req)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second request while active: status = %q, want 200", resp.Status)
	}
	_ = readBody(t, resp)

	// Now go idle: the instance must close the stream near the idle limit, well
	// before our generous client read deadline.
	_ = stream.SetReadDeadline(time.Now().Add(4 * time.Second))
	start := time.Now()
	var one [1]byte
	if _, err := stream.Read(one[:]); err == nil {
		t.Fatal("expected the idle stream to be closed, but Read returned data")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("idle stream stayed open for %v, want close near the %v idle limit", elapsed, idle)
	}
}
