// Package tunnel implements the GoGen side of the concentrator tunnel wire
// contract (CONCENTRATOR_PLAN.md §2.2, §3.2, §3.3): the WebSocket dial and the
// hello handshake, the yamux session multiplexed over that socket, and the
// in-process HTTP server that serves the local web UI over the streams the
// homebase opens.
//
// GoGen is always the initiator and the yamux server: the homebase opens one
// stream per proxied HTTP connection and this side accepts them.
package tunnel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

const (
	// Subprotocol is the WebSocket subprotocol the contract pins: the homebase
	// offers it, GoGen requires it back.
	Subprotocol = "gogen-tunnel.v1"

	// ProtocolVersion is the tunnel protocol version carried in the hello
	// frame. Anything else is answered with hello_err{code:"protocol"}.
	ProtocolVersion = 1

	// tunnelPath is the contract's endpoint path, appended to the configured
	// base URL.
	tunnelPath = "tunnel"

	// handshakeTimeout bounds the hello/hello_ok exchange: the homebase answers
	// within 10 s or the instance closes and retries.
	handshakeTimeout = 10 * time.Second

	// maxFrameBytes bounds one WebSocket frame read from the homebase. It is a
	// safety valve, not a contract limit: the homebase is the trusted peer, but
	// a frame that does not arrive must not reserve gigabytes before anything
	// looks at it. Every legitimate frame is a yamux chunk (at most the 1 MiB
	// stream window) or one of the small JSON frames.
	maxFrameBytes = 8 << 20
)

// Hello is the first frame an instance sends after the WebSocket upgrade. All
// fields except Type and Protocol come from the caller; Dial fills those two in
// when they are left zero.
//
// Gogen, InstallID, Hostname, OS and Workspace are claims, not identity: the
// homebase displays them escaped and capped, and never lets them influence
// routing, labels or authorisation.
type Hello struct {
	Type      string `json:"type"`
	Protocol  int    `json:"protocol"`
	Gogen     string `json:"gogen"`
	InstallID string `json:"installId"`
	Hostname  string `json:"hostname"`
	OS        string `json:"os"`
	Workspace string `json:"workspace"`
}

// HelloOK is the homebase's answer to an accepted hello: the socket becomes a
// yamux session right after it. ClientName is the user-assigned label from
// enrollment, never derived from hello.
type HelloOK struct {
	Type           string `json:"type"`
	ClientID       string `json:"clientId"`
	ClientName     string `json:"clientName"`
	AccountEmail   string `json:"accountEmail"`
	HeartbeatSecs  int    `json:"heartbeatSecs"`
	MaxConnections int    `json:"maxConnections"`
}

// HelloErr is the homebase's rejection of the handshake; the socket is closed
// immediately afterwards. Code is one of unknown_key, revoked, protocol, quota
// or rekeyed. NewKey carries the replacement key queued by a dashboard
// rotation when Code is "rekeyed".
type HelloErr struct {
	Type   string `json:"type"`
	Code   string `json:"code"`
	Reason string `json:"reason"`
	NewKey string `json:"newKey,omitempty"`
}

// HelloError is the typed error Dial returns when the homebase answers with a
// hello_err frame. Use errors.As to get at the contract's code:
//
//	var he *HelloError
//	if errors.As(err, &he) && he.Code == "revoked" { ... }
type HelloError struct {
	Code   string
	Reason string
	NewKey string
}

// Error implements error.
func (e *HelloError) Error() string {
	msg := "tunnel: handshake rejected: " + e.Code
	if e.Reason != "" {
		msg += ": " + e.Reason
	}
	return msg
}

// Session is a live tunnel: the WebSocket, the byte-stream shim over it and
// the yamux session multiplexed on top. GoGen is the yamux server side, so the
// streams arrive here; use Serve to hand them to an HTTP server.
type Session struct {
	conn *Conn
	mux  *yamux.Session
	info HelloOK
	once sync.Once
}

// Dial opens a tunnel to baseURL, performs the hello handshake and returns the
// multiplexed session.
//
// baseURL is the homebase's tunnel base: https:// and http:// (or wss:// and
// ws://) are accepted and converted to ws(s), and the contract's /tunnel path
// is appended unless the URL already names it. apiKey travels only in the
// Authorization header, never in the URL. Transport security policy — which is
// what refuses a plaintext scheme for anything but a loopback dev host — is the
// caller's gate, not Dial's: Dial converts the scheme it is given.
//
// A hello_err reply is reported as a *HelloError carrying the contract's code.
// The hello and hello_ok frames must arrive within 10 seconds.
func Dial(ctx context.Context, baseURL, apiKey string, hello Hello) (*Session, error) {
	endpoint, err := tunnelEndpoint(baseURL)
	if err != nil {
		return nil, err
	}
	if apiKey == "" {
		return nil, errors.New("tunnel: api key is required")
	}
	if hello.Type == "" {
		hello.Type = "hello"
	}
	if hello.Protocol == 0 {
		hello.Protocol = ProtocolVersion
	}

	dialer := *websocket.DefaultDialer
	dialer.Subprotocols = []string{Subprotocol}
	dialer.HandshakeTimeout = handshakeTimeout

	header := http.Header{}
	header.Set("Authorization", "Bearer "+apiKey)
	if hello.Gogen != "" {
		// The contract's User-Agent line: gogen/<rev>.
		header.Set("User-Agent", hello.Gogen)
	}

	ws, resp, err := dialer.DialContext(ctx, endpoint, header)
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, fmt.Errorf("tunnel: dial %s: %w (http %s)", endpoint, err, resp.Status)
		}
		return nil, fmt.Errorf("tunnel: dial %s: %w", endpoint, err)
	}
	if got := ws.Subprotocol(); got != Subprotocol {
		_ = ws.Close()
		return nil, fmt.Errorf("tunnel: homebase selected subprotocol %q, want %q", got, Subprotocol)
	}
	// Safety valve on frame size. The homebase is the trusted peer, but a
	// corrupt or hostile frame must not be able to reserve gigabytes before
	// anything looks at it: every legitimate frame is a yamux chunk (at most
	// the 1 MiB stream window) or one of the small JSON frames (hello_ok, the
	// control-stream lines).
	ws.SetReadLimit(maxFrameBytes)

	ok, err := handshake(ws, hello)
	if err != nil {
		_ = ws.Close()
		return nil, err
	}

	// The handshake deadlines must be cleared before the read loop takes over:
	// gorilla treats a deadline on the socket as fatal.
	_ = ws.SetWriteDeadline(time.Time{})
	_ = ws.SetReadDeadline(time.Time{})

	conn := NewConn(ws)
	mux, err := yamux.Server(conn, yamuxConfig())
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("tunnel: start yamux session: %w", err)
	}
	return &Session{conn: conn, mux: mux, info: ok}, nil
}

// handshake writes the hello frame and reads the reply, returning the parsed
// hello_ok or a *HelloError.
func handshake(ws *websocket.Conn, hello Hello) (HelloOK, error) {
	_ = ws.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	if err := ws.WriteJSON(hello); err != nil {
		return HelloOK{}, fmt.Errorf("tunnel: send hello: %w", err)
	}
	_ = ws.SetReadDeadline(time.Now().Add(handshakeTimeout))
	_, data, err := ws.ReadMessage()
	if err != nil {
		return HelloOK{}, fmt.Errorf("tunnel: read hello reply: %w", err)
	}

	var reply struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		return HelloOK{}, fmt.Errorf("tunnel: decode hello reply: %w", err)
	}
	switch reply.Type {
	case "hello_ok":
		var ok HelloOK
		if err := json.Unmarshal(data, &ok); err != nil {
			return HelloOK{}, fmt.Errorf("tunnel: decode hello_ok: %w", err)
		}
		return ok, nil
	case "hello_err":
		var rejected HelloErr
		if err := json.Unmarshal(data, &rejected); err != nil {
			return HelloOK{}, fmt.Errorf("tunnel: decode hello_err: %w", err)
		}
		return HelloOK{}, &HelloError{Code: rejected.Code, Reason: rejected.Reason, NewKey: rejected.NewKey}
	default:
		return HelloOK{}, fmt.Errorf("tunnel: unexpected hello reply type %q", reply.Type)
	}
}

// tunnelEndpoint converts a configured base URL into the tunnel WebSocket URL:
// https/http become wss/ws, and the contract's /tunnel path is appended unless
// the URL already ends with it.
func tunnelEndpoint(base string) (string, error) {
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("tunnel: base url is empty")
	}
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("tunnel: parse base url: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "https", "wss":
		u.Scheme = "wss"
	case "http", "ws":
		u.Scheme = "ws"
	default:
		return "", fmt.Errorf("tunnel: unsupported url scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return "", fmt.Errorf("tunnel: base url %q has no host", base)
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if !strings.HasSuffix(u.Path, "/"+tunnelPath) {
		u.Path += "/" + tunnelPath
	}
	return u.String(), nil
}

// yamuxConfig is the session configuration both ends of the contract share
// (§3.3): a 1 MiB stream window for multi-MB history snapshots on high-RTT
// links, the default keepalive (30 s ping, 10 s write timeout), a 75 s
// stream-open timeout, and no logger — session death is observed through
// stream errors and CloseChan instead.
func yamuxConfig() *yamux.Config {
	c := yamux.DefaultConfig()
	c.MaxStreamWindowSize = 1 << 20
	c.StreamOpenTimeout = 75 * time.Second
	c.LogOutput = io.Discard
	return c
}

// Info returns the hello_ok details the homebase answered with.
func (s *Session) Info() HelloOK { return s.info }

// AcceptStream waits for the next stream the homebase opened. Each stream is
// one proxied HTTP/1.1 connection, served by an http.Server (see Serve).
func (s *Session) AcceptStream() (net.Conn, error) {
	stream, err := s.mux.AcceptStream()
	if err != nil {
		return nil, fmt.Errorf("tunnel: accept stream: %w", err)
	}
	return stream, nil
}

// OpenStream opens a stream in the instance → homebase direction. yamux lets
// both ends open streams, so the instance can carry its own traffic alongside
// the streams the homebase opens — the control stream of
// CONCENTRATOR_PLAN.md §3.4 (stats heartbeats and event lines) is the one
// caller.
func (s *Session) OpenStream() (net.Conn, error) {
	stream, err := s.mux.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("tunnel: open stream: %w", err)
	}
	return stream, nil
}

// CloseChan is closed once the session has ended: peer close, socket failure
// or Close.
func (s *Session) CloseChan() <-chan struct{} { return s.mux.CloseChan() }

// Close ends the session and the WebSocket under it. It is safe to call more
// than once.
func (s *Session) Close() error {
	var err error
	s.once.Do(func() {
		if closeErr := s.mux.Close(); closeErr != nil {
			err = closeErr
		}
		// The session closes the shim too; closing it again is a no-op and
		// keeps the socket lifetime obvious.
		if closeErr := s.conn.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
	})
	return err
}
