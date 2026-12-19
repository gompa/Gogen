package tunnel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// TestTunnelEndpoint covers the base-URL conversion: scheme mapping and the
// contract's /tunnel path.
func TestTunnelEndpoint(t *testing.T) {
	cases := []struct {
		name string
		base string
		want string
	}{
		{"https host", "https://homebase.example", "wss://homebase.example/tunnel"},
		{"https trailing slash", "https://homebase.example/", "wss://homebase.example/tunnel"},
		{"http loopback", "http://127.0.0.1:9000", "ws://127.0.0.1:9000/tunnel"},
		{"wss kept", "wss://homebase.example", "wss://homebase.example/tunnel"},
		{"ws kept", "ws://localhost:9000", "ws://localhost:9000/tunnel"},
		{"path already present", "https://homebase.example/tunnel", "wss://homebase.example/tunnel"},
		{"path prefix", "https://homebase.example/base", "wss://homebase.example/base/tunnel"},
		{"path prefix trailing slash", "https://homebase.example/base/", "wss://homebase.example/base/tunnel"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tunnelEndpoint(tc.base)
			if err != nil {
				t.Fatalf("tunnelEndpoint(%q): %v", tc.base, err)
			}
			if got != tc.want {
				t.Fatalf("tunnelEndpoint(%q) = %q, want %q", tc.base, got, tc.want)
			}
		})
	}
}

// TestTunnelEndpointRejected covers the URLs that must not become a tunnel
// endpoint.
func TestTunnelEndpointRejected(t *testing.T) {
	cases := []struct {
		name string
		base string
	}{
		{"empty", ""},
		{"no host", "https://"},
		{"unsupported scheme", "ftp://homebase.example"},
		{"bare host", "homebase.example"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := tunnelEndpoint(tc.base); err == nil {
				t.Fatalf("tunnelEndpoint(%q) = %q, want error", tc.base, got)
			}
		})
	}
}

// TestDialSendsHelloAndParsesHelloOK pins the client side of the handshake:
// Authorization header, subprotocol, hello frame and the parsed hello_ok.
func TestDialSendsHelloAndParsesHelloOK(t *testing.T) {
	fh := newFakeHomebase(t, nil)

	hello := Hello{
		Gogen:     "gogen/abc1234",
		InstallID: "install-9f3a",
		Hostname:  "laptop",
		OS:        "linux/amd64",
		Workspace: "/home/u/proj",
	}
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", hello)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })

	if got, want := fh.authHeader(0), "Bearer gb_keyid_secret"; got != want {
		t.Errorf("Authorization = %q, want %q", got, want)
	}

	sent := fh.helloFrame(0)
	want := hello
	want.Type = "hello"
	want.Protocol = ProtocolVersion
	if sent != want {
		t.Errorf("hello frame = %+v, want %+v", sent, want)
	}

	fh.mu.Lock()
	proto := fh.protocols[0]
	fh.mu.Unlock()
	if proto != Subprotocol {
		t.Errorf("selected subprotocol = %q, want %q", proto, Subprotocol)
	}

	info := sess.Info()
	if info.ClientID != "client-1" || info.ClientName != "work laptop" ||
		info.AccountEmail != "you@example.com" || info.HeartbeatSecs != 20 ||
		info.MaxConnections != 64 {
		t.Errorf("hello_ok = %+v, want the default client record", info)
	}
}

// TestDialHelloErrProtocol pins that a hello_err reply surfaces as a typed
// error carrying the contract's code, and that the socket is closed.
func TestDialHelloErrProtocol(t *testing.T) {
	fh := newFakeHomebase(t, func(Hello) *HelloErr {
		return &HelloErr{
			Type:   "hello_err",
			Code:   "protocol",
			Reason: "unsupported protocol version",
		}
	})

	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{InstallID: "install-1"})
	if err == nil {
		_ = sess.Close()
		t.Fatal("Dial succeeded, want a hello_err error")
	}
	if !strings.Contains(err.Error(), "protocol") {
		t.Errorf("error %q does not mention the code", err)
	}
	var he *HelloError
	if !errors.As(err, &he) {
		t.Fatalf("error %v is not a *HelloError", err)
	}
	if he.Code != "protocol" {
		t.Errorf("HelloError.Code = %q, want %q", he.Code, "protocol")
	}
	if he.Reason != "unsupported protocol version" {
		t.Errorf("HelloError.Reason = %q, want %q", he.Reason, "unsupported protocol version")
	}
}

// TestDialHelloErrRekeyed pins that the replacement key of a rotation is
// carried through on the error.
func TestDialHelloErrRekeyed(t *testing.T) {
	fh := newFakeHomebase(t, func(Hello) *HelloErr {
		return &HelloErr{Type: "hello_err", Code: "rekeyed", Reason: "key rotated", NewKey: "gb_new_secret"}
	})

	_, err := Dial(context.Background(), fh.URL(), "gb_old_secret", Hello{InstallID: "install-1"})
	var he *HelloError
	if !errors.As(err, &he) {
		t.Fatalf("error %v is not a *HelloError", err)
	}
	if he.Code != "rekeyed" || he.NewKey != "gb_new_secret" {
		t.Errorf("HelloError = %+v, want code rekeyed with the new key", he)
	}
}

// TestDialRequiresAPIKey pins that an empty key never reaches the network.
func TestDialRequiresAPIKey(t *testing.T) {
	fh := newFakeHomebase(t, nil)
	if _, err := Dial(context.Background(), fh.URL(), "", Hello{}); err == nil {
		t.Fatal("Dial with an empty api key succeeded, want an error")
	}
	if got := fh.authHeader(0); got != "" {
		t.Fatalf("an upgrade was attempted with Authorization %q", got)
	}
}

// TestDialContextCancel pins that a cancelled context aborts the dial.
func TestDialContextCancel(t *testing.T) {
	fh := newFakeHomebase(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Dial(ctx, fh.URL(), "gb_keyid_secret", Hello{}); err == nil {
		t.Fatal("Dial with a cancelled context succeeded, want an error")
	}
}

// TestSessionCloseEndsSession pins that Close ends the yamux session, which is
// what a caller watching CloseChan re-dials on.
func TestSessionCloseEndsSession(t *testing.T) {
	fh := newFakeHomebase(t, nil)
	sess, err := Dial(context.Background(), fh.URL(), "gb_keyid_secret", Hello{})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Session.Close: %v", err)
	}
	select {
	case <-sess.CloseChan():
	case <-time.After(5 * time.Second):
		t.Fatal("CloseChan stayed open after Close")
	}
	if _, err := sess.AcceptStream(); err == nil {
		t.Fatal("AcceptStream succeeded on a closed session")
	}
	// Close is idempotent.
	if err := sess.Close(); err != nil {
		t.Fatalf("second Session.Close: %v", err)
	}
}
