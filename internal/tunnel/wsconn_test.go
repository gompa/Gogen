package tunnel

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// wsPair returns a connected WebSocket pair over a throwaway httptest server.
func wsPair(t *testing.T) (client, server *websocket.Conn) {
	t.Helper()
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	accepted := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- ws
	}))
	t.Cleanup(srv.Close)

	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http")
	client, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial test websocket: %v", err)
	}
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	select {
	case server = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("test websocket was not accepted")
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

// TestConnStreamsBytes pins that binary frames come out of Read as one byte
// stream, across frame boundaries.
func TestConnStreamsBytes(t *testing.T) {
	client, server := wsPair(t)
	conn := NewConn(server)
	t.Cleanup(func() { _ = conn.Close() })

	for _, part := range []string{"hello ", "tunnel ", "bytes"} {
		if err := client.WriteMessage(websocket.BinaryMessage, []byte(part)); err != nil {
			t.Fatalf("write %q: %v", part, err)
		}
	}

	buf := make([]byte, 5) // deliberately smaller than a frame
	var got strings.Builder
	for got.Len() < len("hello tunnel bytes") {
		n, err := conn.Read(buf)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		got.Write(buf[:n])
	}
	if got.String() != "hello tunnel bytes" {
		t.Fatalf("read %q, want %q", got.String(), "hello tunnel bytes")
	}
}

// TestConnWriteSendsBinaryFrame pins that Write puts the bytes on the wire as
// a binary frame the peer can read back.
func TestConnWriteSendsBinaryFrame(t *testing.T) {
	client, server := wsPair(t)
	conn := NewConn(server)
	t.Cleanup(func() { _ = conn.Close() })

	go func() {
		_, _ = conn.Write([]byte("from gogen"))
	}()
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	mt, data, err := client.ReadMessage()
	if err != nil {
		t.Fatalf("peer read: %v", err)
	}
	if mt != websocket.BinaryMessage || string(data) != "from gogen" {
		t.Fatalf("peer read %v %q, want binary %q", mt, data, "from gogen")
	}
}

// TestConnReadDeadlineKeepsSocketAlive is the gotcha the shim exists for: a
// read deadline must expire on this side without killing the WebSocket, so
// net/http's abortPendingRead does not tear the tunnel down.
func TestConnReadDeadlineKeepsSocketAlive(t *testing.T) {
	client, server := wsPair(t)
	conn := NewConn(server)
	t.Cleanup(func() { _ = conn.Close() })

	buf := make([]byte, 32)

	// A deadline in the past fails immediately and is identifiable as a
	// timeout, which is what net/http checks.
	if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, err := conn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read = %v, want os.ErrDeadlineExceeded", err)
	}
	var netErr net.Error
	if !errors.As(os.ErrDeadlineExceeded, &netErr) || !netErr.Timeout() {
		t.Fatal("os.ErrDeadlineExceeded no longer satisfies net.Error.Timeout()")
	}

	// A deadline that expires while Read is parked returns the timeout too.
	if err := conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, err := conn.Read(buf); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read = %v, want os.ErrDeadlineExceeded", err)
	}

	// Clearing the deadline leaves a live socket: the frame written after the
	// timeouts still arrives, which is exactly what a gorilla-level deadline
	// would have made impossible.
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear read deadline: %v", err)
	}
	if err := client.WriteMessage(websocket.BinaryMessage, []byte("still here")); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("Read after clearing the deadline: %v", err)
	}
	if string(buf[:n]) != "still here" {
		t.Fatalf("read %q, want %q", buf[:n], "still here")
	}
}

// TestConnSetReadDeadlineWakesBlockedRead pins that a parked Read re-evaluates
// when the deadline is changed — net/http relies on it to interrupt itself.
func TestConnSetReadDeadlineWakesBlockedRead(t *testing.T) {
	_, server := wsPair(t)
	conn := NewConn(server)
	t.Cleanup(func() { _ = conn.Close() })

	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		buf := make([]byte, 8)
		n, err := conn.Read(buf)
		done <- result{n, err}
	}()

	select {
	case r := <-done:
		t.Fatalf("Read returned before the deadline was set: n=%d err=%v", r.n, r.err)
	case <-time.After(30 * time.Millisecond):
	}

	if err := conn.SetReadDeadline(time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	select {
	case r := <-done:
		if !errors.Is(r.err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read = %v, want os.ErrDeadlineExceeded", r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SetReadDeadline did not wake the blocked Read")
	}
}

// TestConnCloseWakesRead pins that Close ends a blocked Read with net.ErrClosed
// and closes the WebSocket once.
func TestConnCloseWakesRead(t *testing.T) {
	client, server := wsPair(t)
	conn := NewConn(server)

	errc := make(chan error, 1)
	go func() {
		buf := make([]byte, 8)
		_, err := conn.Read(buf)
		errc <- err
	}()
	time.Sleep(30 * time.Millisecond)

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case err := <-errc:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Read after Close = %v, want net.ErrClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not wake the blocked Read")
	}

	select {
	case <-conn.Closed():
	case <-time.After(5 * time.Second):
		t.Fatal("Closed() channel stayed open after Close")
	}
	// The peer sees the socket go away.
	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := client.ReadMessage(); err == nil {
		t.Fatal("peer read succeeded after the shim was closed")
	}
	// Close is idempotent.
	if err := conn.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}
