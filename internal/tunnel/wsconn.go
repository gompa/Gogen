package tunnel

import (
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Conn adapts one tunnel WebSocket into a net.Conn: each binary frame is byte
// stream content. It is the transport the yamux session runs over.
//
// A dedicated goroutine does the reading, and that is deliberate. net/http
// interrupts its own background read by setting the read deadline into the
// past (connReader.abortPendingRead → SetReadDeadline(aLongTimeAgo)), and
// gorilla treats any read error — a deadline timeout included — as fatal to
// the socket. So Read never calls ws.ReadMessage: it consumes payloads from a
// channel and enforces the deadline itself, returning os.ErrDeadlineExceeded
// (which satisfies net.Error.Timeout()). SetReadDeadline only wakes a blocked
// Read so it re-evaluates; the WebSocket underneath keeps reading.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex

	// mu guards the read state below; it is a leaf lock (never held across a
	// channel operation).
	mu           sync.Mutex
	buf          []byte
	readDeadline time.Time
	deadlineCh   chan struct{}
	readErr      error

	incoming chan []byte
	closed   chan struct{}
	once     sync.Once
}

// NewConn wraps a WebSocket whose hello handshake is finished and starts the
// read loop. The caller must not read from ws directly afterwards.
func NewConn(ws *websocket.Conn) *Conn {
	c := &Conn{
		ws:         ws,
		deadlineCh: make(chan struct{}),
		incoming:   make(chan []byte),
		closed:     make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// readLoop moves WebSocket payloads into the incoming channel until the socket
// fails or closes. It is the only reader of the WebSocket, so a deadline set
// through this Conn can never kill the socket.
func (c *Conn) readLoop() {
	defer close(c.incoming)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			c.mu.Lock()
			c.readErr = err
			c.mu.Unlock()
			return
		}
		// gorilla reuses its read buffer, so the payload is copied before it
		// crosses the channel.
		chunk := make([]byte, len(data))
		copy(chunk, data)
		select {
		case c.incoming <- chunk:
		case <-c.closed:
			return
		}
	}
}

// Read returns stream bytes, honouring the current read deadline without
// disturbing the WebSocket underneath.
func (c *Conn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		if len(c.buf) > 0 {
			n := copy(p, c.buf)
			c.buf = c.buf[n:]
			c.mu.Unlock()
			return n, nil
		}
		deadline, notify := c.readDeadline, c.deadlineCh
		c.mu.Unlock()

		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return 0, os.ErrDeadlineExceeded
		}
		var timerC <-chan time.Time
		var timer *time.Timer
		if !deadline.IsZero() {
			timer = time.NewTimer(time.Until(deadline))
			timerC = timer.C
		}
		stop := func() {
			if timer != nil {
				timer.Stop()
			}
		}
		select {
		case chunk, ok := <-c.incoming:
			stop()
			if !ok {
				return 0, c.err()
			}
			c.mu.Lock()
			c.buf = chunk
			n := copy(p, c.buf)
			c.buf = c.buf[n:]
			c.mu.Unlock()
			return n, nil
		case <-timerC:
			return 0, os.ErrDeadlineExceeded
		case <-notify:
			stop()
			continue // the deadline changed: re-evaluate it
		case <-c.closed:
			stop()
			return 0, net.ErrClosed
		}
	}
}

// err reports why the socket's read loop stopped.
func (c *Conn) err() error {
	c.mu.Lock()
	readErr := c.readErr
	c.mu.Unlock()
	if readErr == nil {
		return io.EOF
	}
	// A clean WebSocket close is an end of stream, not a failure: anything
	// else would be logged by net/http as an unexpected read error.
	if websocket.IsCloseError(readErr, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
		return io.EOF
	}
	return readErr
}

// Write sends p as one binary frame. Writes are serialised by a mutex, as
// gorilla allows only one concurrent writer.
func (c *Conn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if err := c.ws.WriteMessage(websocket.BinaryMessage, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Close closes the WebSocket once and wakes any blocked Read.
func (c *Conn) Close() error {
	var err error
	c.once.Do(func() {
		err = c.ws.Close()
		close(c.closed)
	})
	return err
}

// Closed is closed once Close has run.
func (c *Conn) Closed() <-chan struct{} { return c.closed }

// LocalAddr implements net.Conn.
func (c *Conn) LocalAddr() net.Addr { return c.ws.LocalAddr() }

// RemoteAddr implements net.Conn.
func (c *Conn) RemoteAddr() net.Addr { return c.ws.RemoteAddr() }

// SetDeadline implements net.Conn.
func (c *Conn) SetDeadline(t time.Time) error {
	_ = c.SetReadDeadline(t)
	return c.SetWriteDeadline(t)
}

// SetReadDeadline records the deadline and wakes a blocked Read so it
// re-evaluates it. The WebSocket keeps reading.
func (c *Conn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.readDeadline = t
	// Close-and-replace wakes every Read parked on the old channel.
	close(c.deadlineCh)
	c.deadlineCh = make(chan struct{})
	c.mu.Unlock()
	return nil
}

// SetWriteDeadline implements net.Conn; the WebSocket honours the deadline
// itself, so it is passed straight through.
func (c *Conn) SetWriteDeadline(t time.Time) error { return c.ws.SetWriteDeadline(t) }

var _ net.Conn = (*Conn)(nil)
