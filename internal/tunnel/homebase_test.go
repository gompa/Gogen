package tunnel

import (
	"bufio"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"
)

// fakeHomebase is an in-process concentrator speaking the server side of the
// wire contract: it upgrades GET /tunnel on the pinned subprotocol, records the
// Authorization header and the hello frame, answers the handshake and then
// hands the socket to a yamux client session — the side that opens streams.
type fakeHomebase struct {
	t   *testing.T
	srv *httptest.Server

	// reply decides the handshake answer: a non-nil *HelloErr rejects the
	// hello, nil answers the default hello_ok.
	reply func(Hello) *HelloErr

	mu        sync.Mutex
	auths     []string
	hellos    []Hello
	protocols []string
	sess      *yamux.Session

	sessions chan *yamux.Session
}

// defaultHelloOK is the answer the fake homebase sends unless reply rejects.
func defaultHelloOK() HelloOK {
	return HelloOK{
		Type:           "hello_ok",
		ClientID:       "client-1",
		ClientName:     "work laptop",
		AccountEmail:   "you@example.com",
		HeartbeatSecs:  20,
		MaxConnections: 64,
	}
}

// newFakeHomebase starts the fake concentrator and cleans it up with the test.
func newFakeHomebase(t *testing.T, reply func(Hello) *HelloErr) *fakeHomebase {
	t.Helper()
	fh := &fakeHomebase{t: t, reply: reply, sessions: make(chan *yamux.Session, 4)}

	upgrader := websocket.Upgrader{
		Subprotocols: []string{Subprotocol},
		// The tunnel client is GoGen, not a browser: it authenticates with the
		// bearer key, so an origin check would only reject real clients.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnel", func(w http.ResponseWriter, r *http.Request) {
		fh.mu.Lock()
		fh.auths = append(fh.auths, r.Header.Get("Authorization"))
		fh.mu.Unlock()

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return // Upgrade already wrote the HTTP error
		}
		fh.mu.Lock()
		fh.protocols = append(fh.protocols, ws.Subprotocol())
		fh.mu.Unlock()

		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, data, err := ws.ReadMessage()
		if err != nil {
			_ = ws.Close()
			return
		}
		var hello Hello
		if err := json.Unmarshal(data, &hello); err != nil {
			_ = ws.Close()
			return
		}
		fh.mu.Lock()
		fh.hellos = append(fh.hellos, hello)
		fh.mu.Unlock()

		var answer any = defaultHelloOK()
		var rejected *HelloErr
		if fh.reply != nil {
			rejected = fh.reply(hello)
		}
		if rejected != nil {
			answer = rejected
		}

		_ = ws.SetReadDeadline(time.Time{})
		_ = ws.SetWriteDeadline(time.Now().Add(10 * time.Second))
		err = ws.WriteJSON(answer)
		_ = ws.SetWriteDeadline(time.Time{})
		if err != nil || rejected != nil {
			_ = ws.Close()
			return
		}

		// Past hello_ok the socket is a yamux session; the homebase opens the
		// streams.
		sess, err := yamux.Client(NewConn(ws), yamuxConfig())
		if err != nil {
			_ = ws.Close()
			return
		}
		fh.sessions <- sess
	})
	fh.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		fh.mu.Lock()
		sess := fh.sess
		fh.mu.Unlock()
		if sess != nil {
			_ = sess.Close()
		}
		for {
			select {
			case sess := <-fh.sessions:
				_ = sess.Close()
			default:
				fh.srv.Close()
				return
			}
		}
	})
	return fh
}

// URL is the base URL a GoGen instance would be configured with.
func (fh *fakeHomebase) URL() string { return fh.srv.URL }

// authHeader returns the Authorization header of the n-th upgrade.
func (fh *fakeHomebase) authHeader(n int) string {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if n >= len(fh.auths) {
		return ""
	}
	return fh.auths[n]
}

// helloFrame returns the hello of the n-th upgrade.
func (fh *fakeHomebase) helloFrame(n int) Hello {
	fh.mu.Lock()
	defer fh.mu.Unlock()
	if n >= len(fh.hellos) {
		return Hello{}
	}
	return fh.hellos[n]
}

// session waits for the yamux session of a completed handshake.
func (fh *fakeHomebase) session(t *testing.T) *yamux.Session {
	t.Helper()
	fh.mu.Lock()
	cached := fh.sess
	fh.mu.Unlock()
	if cached != nil {
		return cached
	}
	select {
	case sess := <-fh.sessions:
		fh.mu.Lock()
		fh.sess = sess
		fh.mu.Unlock()
		t.Cleanup(func() { _ = sess.Close() })
		return sess
	case <-time.After(5 * time.Second):
		fh.t.Fatal("fake homebase: no yamux session was established")
		return nil
	}
}

// openStream opens one stream, the way the homebase opens one per proxied
// HTTP connection.
func (fh *fakeHomebase) openStream(t *testing.T) net.Conn {
	t.Helper()
	stream, err := fh.session(t).OpenStream()
	if err != nil {
		t.Fatalf("fake homebase: open stream: %v", err)
	}
	t.Cleanup(func() { _ = stream.Close() })
	return stream
}

// rawRequest writes a raw HTTP/1.1 request into a stream and reads the
// response, exactly what the homebase's per-connection proxy does.
func rawRequest(t *testing.T, stream net.Conn, request string) *http.Response {
	t.Helper()
	if _, err := stream.Write([]byte(request)); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp
}

// readBody reads and closes a response body.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(data)
}

// recorded is what a stand-in GoGen web server saw for one request.
type recorded struct {
	Method  string
	Path    string
	Host    string
	Headers http.Header
}

// fakeWebServer stands in for the local GoGen web server: it records what
// arrived and answers, with a /ws endpoint that behaves like the real one
// (Host/Origin loopback checks, token required, echo).
type fakeWebServer struct {
	srv       *httptest.Server
	wantToken string

	mu       sync.Mutex
	requests []recorded
	wsReqs   []recorded
}

// newFakeWebServer starts the stand-in web server; wantToken is the token the
// real server would require on X-Gogen-Token.
func newFakeWebServer(t *testing.T, wantToken string) *fakeWebServer {
	t.Helper()
	fw := &fakeWebServer{wantToken: wantToken}

	upgrader := websocket.Upgrader{
		// No CheckOrigin override: gorilla's default requires Origin and Host
		// to match, which is gogen's own rule after the proxy's rewrite.
		EnableCompression: true,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fw.record(r)
		w.Header().Set("Content-Type", "text/plain")
		_, _ = io.WriteString(w, "gogen:"+r.URL.Path)
	})
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHost(r.Host) {
			http.Error(w, "bad host", http.StatusForbidden)
			return
		}
		if r.Header.Get("X-Gogen-Token") != fw.wantToken {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		fw.recordWS(r)
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			if err := ws.WriteMessage(mt, append([]byte("echo:"), data...)); err != nil {
				return
			}
		}
	})

	fw.srv = httptest.NewServer(mux)
	t.Cleanup(fw.srv.Close)
	return fw
}

// port is the loopback port the stand-in web server listens on.
func (fw *fakeWebServer) port(t *testing.T) int {
	t.Helper()
	u, err := url.Parse(fw.srv.URL)
	if err != nil {
		t.Fatalf("parse web server url: %v", err)
	}
	_, portStr, err := net.SplitHostPort(u.Host)
	if err != nil {
		t.Fatalf("split web server host: %v", err)
	}
	port, err := net.LookupPort("tcp", portStr)
	if err != nil {
		t.Fatalf("web server port %q: %v", portStr, err)
	}
	return port
}

// host is the 127.0.0.1:port the proxy is expected to dial and to present.
func (fw *fakeWebServer) host(t *testing.T) string {
	t.Helper()
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(fw.port(t)))
}

// last returns the most recent recorded request.
func (fw *fakeWebServer) last(t *testing.T) recorded {
	t.Helper()
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if len(fw.requests) == 0 {
		t.Fatal("web server: no request arrived")
	}
	return fw.requests[len(fw.requests)-1]
}

// lastWS returns the most recent recorded WebSocket upgrade request.
func (fw *fakeWebServer) lastWS(t *testing.T) recorded {
	t.Helper()
	fw.mu.Lock()
	defer fw.mu.Unlock()
	if len(fw.wsReqs) == 0 {
		t.Fatal("web server: no WebSocket upgrade arrived")
	}
	return fw.wsReqs[len(fw.wsReqs)-1]
}

func (fw *fakeWebServer) record(r *http.Request) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.requests = append(fw.requests, snapshot(r))
}

func (fw *fakeWebServer) recordWS(r *http.Request) {
	fw.mu.Lock()
	defer fw.mu.Unlock()
	fw.wsReqs = append(fw.wsReqs, snapshot(r))
}

func snapshot(r *http.Request) recorded {
	return recorded{Method: r.Method, Path: r.URL.Path, Host: r.Host, Headers: r.Header.Clone()}
}

// isLoopbackHost reports whether a Host header addresses the loopback listener,
// the way gogen's checkWSHost does.
func isLoopbackHost(host string) bool {
	h, _, err := net.SplitHostPort(host)
	if err != nil {
		h = host
	}
	switch strings.Trim(h, "[]") {
	case "127.0.0.1", "localhost", "::1":
		return true
	}
	return false
}
