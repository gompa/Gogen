package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/hashicorp/yamux"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/session"
	"gogen/internal/tunnel"
)

// stubHomebase is a minimal in-process homebase speaking the server side of
// the tunnel wire contract (CONCENTRATOR_PLAN.md §3): it upgrades GET /tunnel
// on the pinned subprotocol, records the Authorization header and the hello
// frame, answers the handshake, and — past hello_ok — hands the socket to a
// yamux session on which it opens streams (one per proxied HTTP connection)
// and accepts the instance's control stream.
type stubHomebase struct {
	t   *testing.T
	srv *httptest.Server

	// reply decides the handshake answer for the n-th dial (0-based). A nil
	// return means the default hello_ok.
	reply func(dial int, h tunnel.Hello) *tunnel.HelloErr

	mu          sync.Mutex
	dials       int
	auths       []string
	hellos      []tunnel.Hello
	lines       []map[string]any
	sessions    []*yamux.Session
	controlConn net.Conn

	lineCh chan map[string]any
}

// stubHelloOK is the handshake answer the stub sends unless reply rejects.
func stubHelloOK() tunnel.HelloOK {
	return tunnel.HelloOK{
		Type:           "hello_ok",
		ClientID:       "client-1",
		ClientName:     "work laptop",
		AccountEmail:   "you@example.com",
		HeartbeatSecs:  1, // fast heartbeat for the tests
		MaxConnections: 64,
	}
}

func newStubHomebase(t *testing.T, reply func(dial int, h tunnel.Hello) *tunnel.HelloErr) *stubHomebase {
	t.Helper()
	sb := &stubHomebase{t: t, reply: reply, lineCh: make(chan map[string]any, 64)}
	upgrader := websocket.Upgrader{
		Subprotocols: []string{tunnel.Subprotocol},
		// The tunnel client is GoGen, not a browser: it authenticates with
		// the bearer key, so an origin check would only reject real clients.
		CheckOrigin: func(*http.Request) bool { return true },
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/tunnel", func(w http.ResponseWriter, r *http.Request) {
		sb.mu.Lock()
		dial := sb.dials
		sb.dials++
		sb.auths = append(sb.auths, r.Header.Get("Authorization"))
		sb.mu.Unlock()

		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
		_, data, err := ws.ReadMessage()
		if err != nil {
			_ = ws.Close()
			return
		}
		var hello tunnel.Hello
		if err := json.Unmarshal(data, &hello); err != nil {
			_ = ws.Close()
			return
		}
		sb.mu.Lock()
		sb.hellos = append(sb.hellos, hello)
		sb.mu.Unlock()

		var answer any = stubHelloOK()
		var rejected *tunnel.HelloErr
		if sb.reply != nil {
			rejected = sb.reply(dial, hello)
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

		// Past hello_ok the socket is a yamux session and the homebase is the
		// client (it opens one stream per proxied HTTP connection).
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		sess, err := yamux.Client(tunnel.NewConn(ws), cfg)
		if err != nil {
			_ = ws.Close()
			return
		}
		sb.mu.Lock()
		sb.sessions = append(sb.sessions, sess)
		sb.mu.Unlock()
		go sb.acceptControl(sess)
	})
	sb.srv = httptest.NewServer(mux)
	t.Cleanup(func() {
		sb.mu.Lock()
		sessions := append([]*yamux.Session(nil), sb.sessions...)
		sb.mu.Unlock()
		for _, sess := range sessions {
			_ = sess.Close()
		}
		sb.srv.Close()
	})
	return sb
}

// acceptControl accepts the streams the instance opens and records every JSON
// line that arrives on them: the tunnel's control stream (§3.4).
func (sb *stubHomebase) acceptControl(sess *yamux.Session) {
	for {
		stream, err := sess.AcceptStream()
		if err != nil {
			return
		}
		sb.mu.Lock()
		if sb.controlConn == nil {
			// The first stream the instance opens is its control stream
			// (CONCENTRATOR_PLAN.md §3.4): the homebase answers on THIS
			// stream with its `bye` frames.
			sb.controlConn = stream
		}
		sb.mu.Unlock()
		go func(c net.Conn) {
			dec := json.NewDecoder(c)
			for {
				var line map[string]any
				if err := dec.Decode(&line); err != nil {
					return
				}
				sb.mu.Lock()
				sb.lines = append(sb.lines, line)
				sb.mu.Unlock()
				select {
				case sb.lineCh <- line:
				default:
				}
			}
		}(stream)
	}
}

// URL is the base URL a GoGen instance dials.
func (sb *stubHomebase) URL() string { return sb.srv.URL }

// dialCount returns how many tunnel upgrades the stub has seen.
func (sb *stubHomebase) dialCount() int {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return sb.dials
}

// authHeader returns the n-th dial's Authorization header.
func (sb *stubHomebase) authHeader(n int) string {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if n >= len(sb.auths) {
		return ""
	}
	return sb.auths[n]
}

// session waits for the yamux session of a completed handshake.
func (sb *stubHomebase) session(t *testing.T) *yamux.Session {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		sb.mu.Lock()
		n := len(sb.sessions)
		var sess *yamux.Session
		if n > 0 {
			sess = sb.sessions[n-1]
		}
		sb.mu.Unlock()
		if sess != nil {
			return sess
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("stub homebase: no yamux session was established")
	return nil
}

// waitLine waits for a control-stream line whose "type" equals want.
func (sb *stubHomebase) waitLine(t *testing.T, want string, timeout time.Duration) map[string]any {
	t.Helper()
	deadline := time.After(timeout)
	for {
		select {
		case line := <-sb.lineCh:
			if line["type"] == want {
				return line
			}
		case <-deadline:
			t.Fatalf("stub homebase: no %q control line within %s", want, timeout)
			return nil
		}
	}
}

// allLines returns every control line recorded so far.
func (sb *stubHomebase) allLines() []map[string]any {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	return append([]map[string]any(nil), sb.lines...)
}

// sendBye writes a bye frame to the instance's control stream (the homebase's
// half of the cancellation contract, §3.10). The frame goes back on the stream
// the instance opened, which is the one its control reader is reading.
func (sb *stubHomebase) sendBye(t *testing.T, reason string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sb.mu.Lock()
		conn := sb.controlConn
		sb.mu.Unlock()
		if conn != nil {
			data, err := json.Marshal(map[string]any{"type": "bye", "reason": reason})
			if err != nil {
				t.Fatalf("marshal bye: %v", err)
			}
			if _, err := conn.Write(append(data, '\n')); err != nil {
				t.Fatalf("write bye: %v", err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("stub homebase: the instance never opened a control stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// newConcentratorServer builds a server + agent whose config points at the
// stub hub, and starts serving it on an ephemeral loopback port (which is what
// starts the tunnel host, exactly like run_web.go does). The hub endpoint is
// built in, so the stub URL travels through the GOGEN_HUB_URL developer
// override.
func newConcentratorServer(t *testing.T, dir, url, key string) (*Server, *agent.Agent) {
	t.Helper()
	cfg := &config.Config{HubEnabled: "on", HubKey: key}
	return newConcentratorServerWith(t, dir, url, cfg)
}

// newConcentratorServerWith is newConcentratorServer with an explicit config,
// so a test can drive the enable rule and the stored-key state directly.
func newConcentratorServerWith(t *testing.T, dir, url string, cfg *config.Config) (*Server, *agent.Agent) {
	t.Helper()
	if url != "" {
		t.Setenv(config.HubURLEnv, url)
	}
	exec := agent.NewExecutor(dir)
	stub := &blockingStub{}
	ctxMgr := contextmgr.NewManager(stub, contextmgr.Settings{ContextLimit: testContextLimit})
	a := agent.NewAgent(stub, exec, ctxMgr)
	a.SessionStore = session.NewStoreWithOptions(true, session.StoreOptions{})
	s := newTestServer(t, a, cfg)
	ln, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.Serve(ctx, ln)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Serve did not return after cancel")
		}
	})
	return s, a
}

// waitConcentratorState waits for the tunnel status to reach want.
func waitConcentratorState(t *testing.T, s *Server, want string, timeout time.Duration) ConcentratorStatus {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		st := s.ConcentratorStatusSnapshot()
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("concentrator state = %q (%s), want %q", st.State, st.Detail, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConcentratorTunnelServesWebUIAndControlStream is the end-to-end check of
// the wired-up client: the enabled tunnel dials out, serves the local web UI
// through a homebase-opened stream, and reports stats over its control stream.
func TestConcentratorTunnelServesWebUIAndControlStream(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")

	st := waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	if st.ClientName != "work laptop" || st.AccountEmail != "you@example.com" {
		t.Fatalf("status = %+v, want the hello_ok identity", st)
	}
	if !st.Enabled || !st.KeySet {
		t.Fatalf("status = %+v, want enabled with a stored key", st)
	}
	if got, want := st.Text, "connected as work laptop"; got != want {
		t.Fatalf("status text = %q, want %q", got, want)
	}
	if st.Locked {
		t.Fatalf("status = %+v, want unlocked (no --hub for this run)", st)
	}

	// The hello frame carries the contract's claims.
	sb.mu.Lock()
	hello := sb.hellos[0]
	sb.mu.Unlock()
	if hello.Protocol != tunnel.ProtocolVersion || hello.Gogen == "" || hello.InstallID == "" || hello.Workspace != dir {
		t.Fatalf("hello = %+v, want protocol/gogen/installId/workspace", hello)
	}
	if got := sb.authHeader(0); got != "Bearer gb_keyid_secret" {
		t.Fatalf("Authorization = %q, want the bearer key", got)
	}

	// The tunnel serves the real local web UI: one homebase-opened stream is
	// one proxied HTTP connection.
	stream, err := sb.session(t).OpenStream()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer func() { _ = stream.Close() }()
	if _, err := stream.Write([]byte("GET / HTTP/1.1\r\nHost: homebase.example\r\n\r\n")); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(stream), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("proxied GET / = %d, want 200 (body %q)", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), "<") {
		t.Fatalf("proxied body looks empty: %q", string(body))
	}

	// Control stream: the stats heartbeat reports the bound web port and the
	// session counters, and never the key or the web token.
	stats := sb.waitLine(t, "stats", 5*time.Second)
	if got := int(stats["webPort"].(float64)); got != s.WebPort() || got == 0 {
		t.Fatalf("stats webPort = %d, want the bound port %d", got, s.WebPort())
	}
	if stats["installId"] == "" || stats["gogen"] == "" || stats["workspace"] != dir {
		t.Fatalf("stats = %v, want installId/gogen/workspace", stats)
	}
	if _, ok := stats["sessions"]; !ok {
		t.Fatalf("stats = %v, want a sessions counter", stats)
	}
	raw, _ := json.Marshal(sb.allLines())
	for _, secret := range []string{"gb_keyid_secret", s.authToken} {
		if secret != "" && strings.Contains(string(raw), secret) {
			t.Fatalf("control stream leaked a secret: %s", raw)
		}
	}
}

// TestConcentratorEventTapReportsTurnEnd pins the broadcast tap: a turn_end
// frame on a session becomes one control-stream event line, with no prompt
// text in it.
func TestConcentratorEventTapReportsTurnEnd(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	rt, ok := s.registry.get(a.SessionID)
	if !ok {
		t.Fatal("the default session runtime is not registered")
	}
	// A failed turn first (the UI's rule: a response starting with "Error:"
	// before turn_end), then a clean one.
	rt.broadcast(WSMessage{Type: "response", Content: "Error: boom", SessionID: a.SessionID})
	rt.broadcast(WSMessage{Type: "turn_end", SessionID: a.SessionID})
	ev := sb.waitLine(t, "event", 5*time.Second)
	if ev["kind"] != "turn_end" || ev["session"] != a.SessionID {
		t.Fatalf("event = %v, want a turn_end for the session", ev)
	}
	if ev["error"] != true {
		t.Fatalf("event error = %v, want true after an Error: response", ev["error"])
	}
	// The derived session label is the first user message, so it must never
	// travel: only a deliberate rename does.
	if ev["label"] != "" {
		t.Fatalf("event label = %v, want empty for a derived label", ev["label"])
	}
	if _, ok := ev["label"]; !ok {
		t.Fatalf("event = %v, want a label field", ev)
	}

	rt.broadcast(WSMessage{Type: "delete_approval", ApprovalID: "a1", SessionID: a.SessionID})
	approval := sb.waitLine(t, "event", 5*time.Second)
	if approval["kind"] != "approval" {
		t.Fatalf("approval event = %v, want kind approval", approval)
	}

	rt.broadcast(WSMessage{Type: "turn_end", SessionID: a.SessionID})
	clean := sb.waitLine(t, "event", 5*time.Second)
	if clean["error"] == true {
		t.Fatalf("event = %v, want error false after a clean turn", clean)
	}
}

// TestConcentratorEventTapNeverBlocks pins the tap's contract: the control
// stream can be stalled and the turn path still never waits on it.
func TestConcentratorEventTapNeverBlocks(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	rt, ok := s.registry.get(a.SessionID)
	if !ok {
		t.Fatal("the default session runtime is not registered")
	}

	// Nothing drains the session queue here: push far more events than it can
	// hold and require every broadcast to return immediately.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 4*concentratorControlQueue + 8 {
			rt.broadcast(WSMessage{Type: "turn_end", SessionID: a.SessionID})
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the tunnel event tap blocked a broadcast")
	}
}

// TestConcentratorRevokedStopsRetrying pins the reason table for a key the
// homebase refuses: stop, log once, surface it in the status — no backoff
// storm.
func TestConcentratorRevokedStopsRetrying(t *testing.T) {
	sb := newStubHomebase(t, func(int, tunnel.Hello) *tunnel.HelloErr {
		return &tunnel.HelloErr{Type: "hello_err", Code: "revoked", Reason: "key was revoked"}
	})
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")

	st := waitConcentratorState(t, s, ConcentratorStateError, 10*time.Second)
	if st.Detail != "revoked" {
		t.Fatalf("status detail = %q, want revoked", st.Detail)
	}
	// It must not keep dialing.
	time.Sleep(300 * time.Millisecond)
	if got := sb.dialCount(); got != 1 {
		t.Fatalf("dial count = %d, want 1 (no retry after revoked)", got)
	}
}

// countConcentratorPumps reports how many hub event-pump goroutines are alive
// in this process (their stack frames name concentratorEventPump).
func countConcentratorPumps() int {
	buf := make([]byte, 1<<20)
	n := runtime.Stack(buf, true)
	return strings.Count(string(buf[:n]), "concentratorEventPump")
}

// TestHubSettingsSaveRestartsTheTunnelOnce pins the shared applyLive group:
// one settings save that carries both hubEnabled and hubAPIKey must restart
// the tunnel host once, not once per key. The host's generation counter moves
// once per stop and once per start, so a single restart is +2 (a second one
// would be +4) — a dial count cannot tell, because the second restart cancels
// the first one's dial before it reaches the hub.
func TestHubSettingsSaveRestartsTheTunnelOnce(t *testing.T) {
	sb := newStubHomebase(t, nil)
	s, _ := newConcentratorServer(t, t.TempDir(), sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	wsSrv := startWSServer(t, s)
	conn := dialWS(t, wsSrv, "/ws")
	defer conn.Close()
	drainHandshake(t, conn)

	before := concentratorGeneration(s)
	err := conn.WriteJSON(WSMessage{
		Type:         "config",
		ConfigFields: []string{"hubEnabled", "hubAPIKey"},
		HubEnabled:   "on",
		HubAPIKey:    "gb_rotated_secret",
	})
	if err != nil {
		t.Fatalf("send config: %v", err)
	}
	// The config broadcast follows the live apply in the same handler, so the
	// generation is settled by the time it lands.
	readUntil(t, conn, 10*time.Second, func(m WSMessage) bool { return m.Type == "config" })
	if moved := concentratorGeneration(s) - before; moved != 2 {
		t.Fatalf("generation moved by %d for one save, want 2 (one stop + one start)", moved)
	}
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
}

// concentratorGeneration reads the tunnel host's lifecycle counter: it moves
// once per stopConcentrator and once per started loop.
func concentratorGeneration(s *Server) uint64 {
	s.concentrator.mu.Lock()
	defer s.concentrator.mu.Unlock()
	return s.concentrator.gen
}

// TestConcentratorControlStreamSkipsOversizedLine pins the control-stream read
// bound: a line over concentratorControlMaxFrame is discarded up to its
// newline rather than growing the reader's buffer or ending it, so the
// `bye`/chat frames that follow are still read.
func TestConcentratorControlStreamSkipsOversizedLine(t *testing.T) {
	sb := newStubHomebase(t, nil)
	s, _, _ := newChatConcentratorServer(t, t.TempDir(), sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	conn := sb.controlStream(t)
	huge := append(bytes.Repeat([]byte("a"), concentratorControlMaxFrame+16), '\n')
	if _, err := conn.Write(huge); err != nil {
		t.Fatalf("write oversized line: %v", err)
	}
	sb.sendChatFrame(t, "alice@example.com", "still here", "")
	waitFor(t, 5*time.Second, func() bool { return len(s.concentrator.chat.recent(10)) == 1 })
	if got := s.concentrator.chat.recent(10); got[0].Text != "still here" {
		t.Fatalf("queued chat = %+v, want the frame after the oversized line", got[0])
	}
}

// controlStream waits for the control stream the instance opened.
func (sb *stubHomebase) controlStream(t *testing.T) net.Conn {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		sb.mu.Lock()
		conn := sb.controlConn
		sb.mu.Unlock()
		if conn != nil {
			return conn
		}
		if time.Now().After(deadline) {
			t.Fatal("stub homebase: the instance never opened a control stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConcentratorLoopbackWarningLoggedOnce pins the dev-endpoint warning:
// concentratorEndpointProblem runs on every dial attempt, so the plaintext
// warning must not repeat on every backoff step.
func TestConcentratorLoopbackWarningLoggedOnce(t *testing.T) {
	prev := log.Writer()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	for range 3 {
		if got := concentratorEndpointProblem("http://127.0.0.1:18080"); got != "" {
			t.Fatalf("loopback http endpoint refused: %q", got)
		}
	}
	first := strings.Count(buf.String(), "WARNING: plaintext")
	for range 5 {
		_ = concentratorEndpointProblem("http://127.0.0.1:18080")
	}
	got := strings.Count(buf.String(), "WARNING: plaintext")
	if got != first || got > 1 {
		t.Fatalf("plaintext warning logged %d times across repeated calls, want at most once (was %d)", got, first)
	}
}

// TestConcentratorRetrySecondsRoundUp pins the "retrying in Ns" text: the
// jittered backoff starts at 0.8 s, which truncation rendered as "0s".
func TestConcentratorRetrySecondsRoundUp(t *testing.T) {
	cases := []struct {
		wait time.Duration
		want int
	}{
		{0, 0},
		{-time.Second, 0},
		{200 * time.Millisecond, 1},
		{800 * time.Millisecond, 1},
		{time.Second, 1},
		{1200 * time.Millisecond, 2},
		{60 * time.Second, 60},
	}
	for _, tc := range cases {
		if got := concentratorSecs(tc.wait); got != tc.want {
			t.Fatalf("concentratorSecs(%v) = %d, want %d", tc.wait, got, tc.want)
		}
	}
}

// TestConcentratorLoopEndingOnItsOwnStopsTheEventPump pins the loop's context
// lifetime: a tunnel loop that returns on its own (here: a revoked key) must
// cancel its context, because the event pump it started only stops on
// ctx.Done(). Without the cancel the pump goroutine leaks for the life of the
// process and every later re-enable adds another one draining the tap.
func TestConcentratorLoopEndingOnItsOwnStopsTheEventPump(t *testing.T) {
	baseline := countConcentratorPumps()
	sb := newStubHomebase(t, func(int, tunnel.Hello) *tunnel.HelloErr {
		return &tunnel.HelloErr{Type: "hello_err", Code: "revoked", Reason: "key was revoked"}
	})
	s, _ := newConcentratorServer(t, t.TempDir(), sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateError, 10*time.Second)

	// Re-arm twice through the same path a settings save uses: each run ends
	// on its own with the revoked answer, so each one must clean its pump up.
	for range 2 {
		s.restartConcentrator()
		waitConcentratorState(t, s, ConcentratorStateError, 10*time.Second)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if got := countConcentratorPumps(); got <= baseline {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("event-pump goroutines = %d, want <= %d (a loop that ended on its own leaked its context)",
				countConcentratorPumps(), baseline)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestConcentratorWithoutWebServerStops pins the terminal "nothing to proxy"
// case: with no listening web server (webPort 0) the tunnel must stop on the
// error instead of completing hello_ok and dropping on every backoff step, and
// the dead control stream must not stay recorded.
func TestConcentratorWithoutWebServerStops(t *testing.T) {
	sb := newStubHomebase(t, nil)
	s, _ := newConcentratorServer(t, t.TempDir(), sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	s.webPort.Store(0)
	s.restartConcentrator()
	st := waitConcentratorState(t, s, ConcentratorStateError, 10*time.Second)
	if st.Detail != concentratorNoWebServerProblem {
		t.Fatalf("status detail = %q, want %q", st.Detail, concentratorNoWebServerProblem)
	}
	// Past the first backoff step (1 s ±20%): a retrying loop would have
	// dialed again by now.
	dials := sb.dialCount()
	time.Sleep(1500 * time.Millisecond)
	if got := sb.dialCount(); got != dials {
		t.Fatalf("dial count = %d after the terminal error, want %d (no retry)", got, dials)
	}
	s.concentrator.mu.Lock()
	ctrl := s.concentrator.control
	s.concentrator.mu.Unlock()
	if ctrl != nil {
		t.Fatal("h.control still points at a dead control stream after the terminal error")
	}
}

// TestConcentratorRekeyedStoresReplacementKey pins the rotation path: the
// replacement key is persisted where the current key lives and the tunnel
// re-dials with it immediately.
func TestConcentratorRekeyedStoresReplacementKey(t *testing.T) {
	sb := newStubHomebase(t, func(dial int, _ tunnel.Hello) *tunnel.HelloErr {
		if dial == 0 {
			return &tunnel.HelloErr{Type: "hello_err", Code: "rekeyed", Reason: "rotated", NewKey: "gb_new_secret"}
		}
		return nil
	})
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_old_secret")

	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	if got := s.ws.GetRuntimeConfig().HubKey; got != "gb_new_secret" {
		t.Fatalf("stored key = %q, want the replacement", got)
	}
	if got := sb.authHeader(1); got != "Bearer gb_new_secret" {
		t.Fatalf("second dial Authorization = %q, want the replacement key", got)
	}
}

// TestConcentratorKillSwitchClosesImmediately pins the Disconnect action: the
// tunnel goes down at once and stays down until it is re-enabled.
func TestConcentratorKillSwitchClosesImmediately(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	dials := sb.dialCount()

	s.disconnectConcentrator()
	st := s.ConcentratorStatusSnapshot()
	if st.State != ConcentratorStateDisconnected {
		t.Fatalf("state = %q, want disconnected", st.State)
	}
	// The backoff loop must not re-dial a latched-down tunnel.
	time.Sleep(300 * time.Millisecond)
	if got := sb.dialCount(); got != dials {
		t.Fatalf("dial count = %d, want %d (the kill switch latches the tunnel down)", got, dials)
	}
	// Re-enabling clears the latch and dials again.
	s.restartConcentrator()
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
}

// TestConcentratorByeKickedBacksOff pins the cancellation contract: a kicked
// tunnel backs off for at least a minute and says so, instead of fighting for
// the slot.
func TestConcentratorByeKickedBacksOff(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	sb.sendBye(t, "kicked")
	st := waitConcentratorState(t, s, ConcentratorStateRetrying, 10*time.Second)
	if st.RetryInSecs < int(concentratorKickedBackoff/time.Second) {
		t.Fatalf("retryInSecs = %d, want at least %d", st.RetryInSecs, int(concentratorKickedBackoff/time.Second))
	}
	if st.Detail != "kicked" {
		t.Fatalf("detail = %q, want kicked", st.Detail)
	}
}

// TestHubOffWithoutConfig pins the enable rule at the server level: the
// persisted hub_enabled toggle off means the host never dials, key or not.
func TestHubOffWithoutConfig(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServerWith(t, dir, sb.URL(), &config.Config{HubKey: "gb_keyid_secret"})
	st := waitConcentratorState(t, s, ConcentratorStateOff, 5*time.Second)
	if st.Enabled {
		t.Fatalf("status = %+v, want off with hub_enabled unset", st)
	}
	if st.KeySet != true {
		t.Fatalf("status = %+v, want the stored key reported", st)
	}
	time.Sleep(200 * time.Millisecond)
	if got := sb.dialCount(); got != 0 {
		t.Fatalf("dial count = %d, want 0 while the toggle is off", got)
	}
}

// TestHubForcedByFlagRunsWithBuiltInEndpoint pins the --hub / GOGEN_HUB rule:
// the run-level override turns the tunnel on (and locks the settings toggle)
// even when the persisted hub_enabled toggle is off, dialing the built-in
// endpoint (GOGEN_HUB_URL in tests).
func TestHubForcedByFlagRunsWithBuiltInEndpoint(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServerWith(t, dir, sb.URL(),
		&config.Config{HubEnabled: "off", HubForced: "on", HubKey: "gb_flag_key"})

	st := waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	if !st.Enabled || !st.Locked {
		t.Fatalf("status = %+v, want enabled and locked by the flag", st)
	}
	if got := sb.authHeader(0); got != "Bearer gb_flag_key" {
		t.Fatalf("Authorization = %q, want the flag-supplied key", got)
	}
	if got, want := st.Host, strings.TrimPrefix(sb.URL(), "http://"); got != want {
		t.Fatalf("status host = %q, want the override host %q", got, want)
	}
}

// TestHubEnabledWithoutKeyIsLoud pins the "never a silent no-op" rule: with
// the endpoint built in, a missing key is the one configuration error left,
// and the tab is told loudly instead of the host doing nothing.
func TestHubEnabledWithoutKeyIsLoud(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServerWith(t, dir, sb.URL(), &config.Config{HubEnabled: "on"})

	st := waitConcentratorState(t, s, ConcentratorStateError, 5*time.Second)
	if st.Detail != concentratorNoKeyProblem {
		t.Fatalf("status = %+v, want the missing-key problem named", st)
	}
	if !strings.Contains(st.Text, "API key") {
		t.Fatalf("status text = %q, want it to name the missing key", st.Text)
	}
	time.Sleep(200 * time.Millisecond)
	if got := sb.dialCount(); got != 0 {
		t.Fatalf("dial count = %d, want 0 without a key", got)
	}
}

// newHubTestServer builds a server that is NOT serving: the Hub tab's Test
// connection op runs the handshake itself, without starting the tunnel host.
func newHubTestServer(t *testing.T, cfg *config.Config) *Server {
	t.Helper()
	exec := agent.NewExecutor(t.TempDir())
	stub := &blockingStub{}
	ctxMgr := contextmgr.NewManager(stub, contextmgr.Settings{ContextLimit: testContextLimit})
	a := agent.NewAgent(stub, exec, ctxMgr)
	a.SessionStore = session.NewStoreWithOptions(true, session.StoreOptions{})
	return newTestServer(t, a, cfg)
}

// TestHubTestConnection pins the Hub tab's Test connection op: it runs the
// handshake against the built-in endpoint with the stored key and never
// enables the tunnel.
func TestHubTestConnection(t *testing.T) {
	sb := newStubHomebase(t, nil)
	t.Setenv(config.HubURLEnv, sb.URL())
	s := newHubTestServer(t, &config.Config{HubKey: "gb_keyid_secret"})

	st, err := s.TestConcentrator(context.Background(), "gb_keyid_secret")
	if err != nil {
		t.Fatalf("TestConcentrator: %v", err)
	}
	if st.State != ConcentratorStateConnected || st.ClientName != "work laptop" {
		t.Fatalf("test status = %+v, want connected as work laptop", st)
	}
	if st.Enabled {
		t.Fatalf("test status = %+v, want Enabled false (a test never enables the tunnel)", st)
	}
	if got := sb.authHeader(0); got != "Bearer gb_keyid_secret" {
		t.Fatalf("Authorization = %q, want the stored key", got)
	}
}

// TestHubTestConnectionWithoutKeyIsLoud pins the empty-key reply: the tab is
// told there is nothing to test with.
func TestHubTestConnectionWithoutKeyIsLoud(t *testing.T) {
	t.Setenv(config.HubURLEnv, "https://hub.example")
	s := newHubTestServer(t, &config.Config{})
	if _, err := s.TestConcentrator(context.Background(), ""); err == nil {
		t.Fatal("TestConcentrator with no key = nil error, want a loud failure")
	}
}

// TestConcentratorStatusNeverCarriesSecrets pins the browser-facing projection:
// the pushed status names the tunnel state and never the key or the token.
func TestConcentratorStatusNeverCarriesSecrets(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, _ := newConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	s.authToken = "web-token-must-not-leak"
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	var msg WSMessage
	s.decorateConfig(&msg)
	if msg.Hub == nil || msg.Hub.State != ConcentratorStateConnected {
		t.Fatalf("decorateConfig status = %+v, want connected", msg.Hub)
	}
	if !msg.HubAPIKeySet {
		t.Fatal("decorateConfig did not report the API key as set")
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal config frame: %v", err)
	}
	for _, secret := range []string{"gb_keyid_secret", "web-token-must-not-leak"} {
		if strings.Contains(string(raw), secret) {
			t.Fatalf("config frame leaked a secret: %s", raw)
		}
	}
}

// TestConcentratorEndpointPolicy pins the transport rule Dial deliberately
// leaves to its caller: TLS only, plaintext only for a loopback dev host.
func TestConcentratorEndpointPolicy(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want bool
	}{
		{"https is accepted", "https://homebase.example", true},
		{"wss is accepted", "wss://homebase.example/tunnel", true},
		{"http to a public host is refused", "http://homebase.example", false},
		{"ws to a public host is refused", "ws://homebase.example", false},
		{"http to loopback is accepted for dev", "http://127.0.0.1:8080", true},
		{"ws to localhost is accepted for dev", "ws://localhost:8080", true},
		{"empty is refused", "", false},
		{"unknown scheme is refused", "ftp://homebase.example", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problem := concentratorEndpointProblem(tt.url)
			if got := problem == ""; got != tt.want {
				t.Fatalf("concentratorEndpointProblem(%q) = %q, accepted=%v, want %v", tt.url, problem, got, tt.want)
			}
		})
	}
}

// TestConcentratorBackoffSchedule pins the reconnect schedule: 1 s → 60 s with
// jitter, and the Retry-After-ish parsing for a quota answer.
func TestConcentratorBackoffSchedule(t *testing.T) {
	if got := concentratorNextBackoff(time.Second); got != 2*time.Second {
		t.Fatalf("next backoff = %v, want 2s", got)
	}
	if got := concentratorNextBackoff(concentratorMaxBackoff); got != concentratorMaxBackoff {
		t.Fatalf("next backoff at the cap = %v, want %v", got, concentratorMaxBackoff)
	}
	for _, base := range []time.Duration{time.Second, 7 * time.Second, concentratorMaxBackoff} {
		got := concentratorJitter(base)
		if got < base-base/5 || got > base+base/5 {
			t.Fatalf("jitter(%v) = %v, want within ±20%%", base, got)
		}
	}
	tests := []struct {
		name   string
		reason string
		want   time.Duration
	}{
		{"plain seconds", "30", 30 * time.Second},
		{"retry after phrase", "retry after 45s", 45 * time.Second},
		{"explicit unit", "90 seconds", 90 * time.Second},
		{"unparsable falls back", "come back later", concentratorDefaultRetryAfter},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := concentratorRetryAfter(tt.reason, concentratorDefaultRetryAfter); got != tt.want {
				t.Fatalf("concentratorRetryAfter(%q) = %v, want %v", tt.reason, got, tt.want)
			}
		})
	}
}

// TestConcentratorFailureClassification pins the contract's reason table.
func TestConcentratorFailureClassification(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantStop bool
		wantKey  string
		wantWait time.Duration
		wantDet  string
	}{
		{"revoked stops", &tunnel.HelloError{Code: "revoked"}, true, "", 0, "revoked"},
		{"unknown_key stops", &tunnel.HelloError{Code: "unknown_key"}, true, "", 0, "unknown_key"},
		{"protocol stops", &tunnel.HelloError{Code: "protocol"}, true, "", 0, "protocol"},
		{"rekeyed carries the new key", &tunnel.HelloError{Code: "rekeyed", NewKey: "gb_new"}, false, "gb_new", 0, "rekeyed"},
		{"quota honours the wait", &tunnel.HelloError{Code: "quota", Reason: "retry after 15s"}, false, "", 15 * time.Second, "quota"},
		{"http 429 honours the default wait", errString("tunnel: dial wss://h/tunnel: bad handshake (http 429 Too Many Requests)"), false, "", concentratorDefaultRetryAfter, "quota"},
		{"network errors just retry", errString("tunnel: dial wss://h/tunnel: connection refused"), false, "", 0, "dial wss://h/tunnel: connection refused"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := concentratorFailure(tt.err)
			if got.stop != tt.wantStop || got.newKey != tt.wantKey || got.wait != tt.wantWait || got.detail != tt.wantDet {
				t.Fatalf("concentratorFailure(%v) = %+v, want stop=%v key=%q wait=%v detail=%q",
					tt.err, got, tt.wantStop, tt.wantKey, tt.wantWait, tt.wantDet)
			}
		})
	}
}

// errString is a tiny error for the table above.
type errString string

func (e errString) Error() string { return string(e) }
