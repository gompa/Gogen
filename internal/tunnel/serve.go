package tunnel

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Stream guard defaults (CONCENTRATOR_PLAN.md §3.3, decision 11): a DoS guard,
// not a product limit. The INSTANCE enforces its own cap independently of the
// peer-advertised HelloOK.MaxConnections, and an over-cap stream is answered
// with HTTP 429 while every healthy stream is left alone.
const (
	// defaultMaxStreams caps concurrent proxied streams per tunnel.
	defaultMaxStreams = 64
	// defaultStreamIdleTimeout closes a stream with no traffic in either
	// direction for this long.
	defaultStreamIdleTimeout = 5 * time.Minute
	// streamRejectWriteTimeout bounds the best-effort 429 response written to
	// an over-cap stream before it is closed.
	streamRejectWriteTimeout = 5 * time.Second
)

// ServeConfig configures Serve.
type ServeConfig struct {
	// WebPort is the port the local GoGen web server listens on. The proxy
	// always dials 127.0.0.1:WebPort — the tunnel is loopback-only by design.
	WebPort int

	// WebToken is this instance's web auth token, injected as X-Gogen-Token
	// on every proxied request. It never leaves the machine.
	WebToken string

	// MaxStreams caps concurrent proxied streams for this tunnel (0 =
	// defaultMaxStreams). It is the instance's own limit, never the peer's
	// advertised HelloOK.MaxConnections.
	MaxStreams int

	// StreamIdleTimeout closes a stream that carries no traffic in either
	// direction for this long (0 = defaultStreamIdleTimeout).
	StreamIdleTimeout time.Duration
}

// Serve runs the tunnel's in-process HTTP server until ctx is cancelled or the
// session ends.
//
// Each stream the homebase opens is one proxied HTTP/1.1 connection: the
// handler is a single-host reverse proxy to the local web server, so the
// instance owns every header rule of CONCENTRATOR_PLAN.md §2.2 and a
// 101 Switching Protocols response passes through as a byte pipe without any
// WebSocket-aware code (httputil.ReverseProxy hijacks and splices it).
//
// Cancelling ctx tears down the in-flight proxied connections and closes the
// session; Serve then returns nil. A session that dies on its own is reported
// as an error so the caller can re-dial.
func (s *Session) Serve(ctx context.Context, cfg ServeConfig) error {
	handler, err := newProxyHandler(cfg)
	if err != nil {
		return err
	}
	srv := &http.Server{
		Handler: handler,
		// Request contexts inherit the tunnel's, so cancelling ctx also
		// cancels every in-flight proxied request.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
		case <-done:
			return
		}
		// Closing the session ends every proxied stream and unblocks the
		// pending AcceptStream, which is what lets the HTTP server shut down;
		// srv.Close then closes whatever connections it still tracks.
		_ = s.Close()
		_ = srv.Close()
	}()

	serveErr := srv.Serve(newStreamListener(s, cfg))
	if ctx.Err() != nil || errors.Is(serveErr, http.ErrServerClosed) {
		return nil
	}
	return fmt.Errorf("tunnel: serve session: %w", serveErr)
}

// streamListener feeds the session's accepted yamux streams to an http.Server:
// one stream is one proxied HTTP/1.1 connection, gated by the per-tunnel stream
// guard. Close is a no-op because the yamux session owns the streams'
// lifetime.
//
// Accept is called from the http.Server's single accept loop, so the cap check
// and increment below are not racy; the active counter is only decremented
// concurrently (from connection Close), which atomic handles.
type streamListener struct {
	session     *Session
	maxStreams  int
	idleTimeout time.Duration
	active      atomic.Int64
}

// newStreamListener builds the guarded stream listener, applying the guard
// defaults for any zero ServeConfig field.
func newStreamListener(s *Session, cfg ServeConfig) *streamListener {
	maxStreams := cfg.MaxStreams
	if maxStreams <= 0 {
		maxStreams = defaultMaxStreams
	}
	idle := cfg.StreamIdleTimeout
	if idle <= 0 {
		idle = defaultStreamIdleTimeout
	}
	return &streamListener{session: s, maxStreams: maxStreams, idleTimeout: idle}
}

// Accept implements net.Listener.
//
// An over-cap stream is NOT returned to the http.Server (that would both strip
// the guard and, if reported as an error, stop the server): it is answered
// directly with HTTP 429 and closed, and the loop accepts the next stream. This
// keeps every healthy stream served while shedding the excess.
func (l *streamListener) Accept() (net.Conn, error) {
	for {
		stream, err := l.session.AcceptStream()
		if err != nil {
			return nil, err
		}
		if l.active.Load() >= int64(l.maxStreams) {
			rejectOverCap(stream)
			continue
		}
		l.active.Add(1)
		return &guardedConn{Conn: stream, listener: l, idle: l.idleTimeout}, nil
	}
}

// rejectOverCap answers one over-cap stream with a minimal HTTP 429 response
// and closes it. Best-effort: the peer may not be reading.
func rejectOverCap(conn net.Conn) {
	_ = conn.SetWriteDeadline(time.Now().Add(streamRejectWriteTimeout))
	const body = "tunnel: too many connections\n"
	_, _ = fmt.Fprintf(conn,
		"HTTP/1.1 429 Too Many Requests\r\n"+
			"Content-Type: text/plain; charset=utf-8\r\n"+
			"Content-Length: %d\r\n"+
			"Connection: close\r\n"+
			"\r\n%s", len(body), body)
	_ = conn.Close()
}

// guardedConn wraps one accepted stream with the two halves of the stream
// guard that live per-connection:
//
//   - it decrements the listener's active counter exactly once when the stream
//     closes, releasing the cap slot;
//   - it applies a sliding idle deadline before every Read/Write, so a stream
//     that is silent in both directions for the idle window is torn down. It
//     re-arms the deadline per operation (rather than once up front) so it
//     survives the http.Server clearing deadlines when it hijacks the
//     connection for a WebSocket upgrade.
type guardedConn struct {
	net.Conn
	listener *streamListener
	idle     time.Duration
	once     sync.Once
}

// Read implements net.Conn: re-arm the idle read deadline, then read.
func (c *guardedConn) Read(p []byte) (int, error) {
	if c.idle > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	}
	return c.Conn.Read(p)
}

// Write implements net.Conn: re-arm the idle write deadline, then write.
func (c *guardedConn) Write(p []byte) (int, error) {
	if c.idle > 0 {
		_ = c.Conn.SetWriteDeadline(time.Now().Add(c.idle))
	}
	return c.Conn.Write(p)
}

// Close implements net.Conn: release the active-stream slot (once) and close
// the stream.
func (c *guardedConn) Close() error {
	c.once.Do(func() { c.listener.active.Add(-1) })
	return c.Conn.Close()
}

// Close implements net.Listener.
func (l *streamListener) Close() error { return nil }

// Addr implements net.Listener.
func (l *streamListener) Addr() net.Addr { return tunnelAddr("yamux") }

// tunnelAddr is the placeholder address the stream listener reports: yamux
// streams have no transport address of their own.
type tunnelAddr string

func (a tunnelAddr) Network() string { return "tunnel" }
func (a tunnelAddr) String() string  { return string(a) }

// newProxyHandler builds the single-host reverse proxy to the local web server.
// It is the whole of GoGen's header policy at the tunnel boundary:
//
//   - inbound Cookie, Authorization and X-Gogen-Token are dropped, so a browser
//     credential never crosses the tunnel and the relay never learns the token
//     it was designed not to have;
//   - X-Gogen-Token is then set to this instance's token;
//   - Host and Origin are rewritten to 127.0.0.1:<webPort>, which is what
//     checkWSHost/checkWSOrigin require — web_allowed_origins stays untouched
//     rather than widened for a hostname the instance does not control;
//   - Sec-WebSocket-Extensions and Accept-Encoding are forwarded unchanged and
//     the transport never compresses, so the browser's own content negotiation
//     and permessage-deflate survive the proxy.
//
// The consequence, stated plainly: the rewrite neutralises the loopback
// defences on purpose. The homebase's authentication is the only barrier
// between the internet and this instance.
func newProxyHandler(cfg ServeConfig) (http.Handler, error) {
	if cfg.WebPort <= 0 || cfg.WebPort > 65535 {
		return nil, fmt.Errorf("tunnel: invalid web port %d", cfg.WebPort)
	}
	host := net.JoinHostPort("127.0.0.1", strconv.Itoa(cfg.WebPort))
	target := &url.URL{Scheme: "http", Host: host}
	origin := target.Scheme + "://" + host

	transport := &http.Transport{
		// The local web server is never reached through an egress proxy, and
		// each proxied connection is a plain HTTP/1.1 one — never HTTP/2.
		Proxy:              nil,
		DialContext:        (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		DisableCompression: true,
		MaxIdleConns:       32,
		IdleConnTimeout:    90 * time.Second,
	}

	return &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The Host header is a header, not the URL: checkWSHost compares
			// it against the loopback names.
			pr.Out.Host = target.Host
			pr.Out.Header.Del("Cookie")
			pr.Out.Header.Del("Authorization")
			pr.Out.Header.Del("X-Gogen-Token")
			pr.Out.Header.Set("X-Gogen-Token", cfg.WebToken)
			pr.Out.Header.Set("Origin", origin)
		},
		Transport: transport,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "tunnel: local web server unreachable", http.StatusBadGateway)
		},
	}, nil
}
