package server

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"gogen/internal/agent"
	"gogen/internal/config"
	"gogen/internal/contextmgr"
	"gogen/internal/session"
)

// newChatConcentratorServer is newConcentratorServer with the blocking stub
// provider returned, so a chat test can observe the turn the delivered message
// starts (and release it at the end).
func newChatConcentratorServer(t *testing.T, dir, url, key string) (*Server, *agent.Agent, *blockingStub) {
	t.Helper()
	exec := agent.NewExecutor(dir)
	stub := newBlockingStub()
	ctxMgr := contextmgr.NewManager(stub, contextmgr.Settings{ContextLimit: testContextLimit})
	a := agent.NewAgent(stub, exec, ctxMgr)
	a.SessionStore = session.NewStoreWithOptions(true, session.StoreOptions{})
	// The hub endpoint is built in; GOGEN_HUB_URL points this test run at the
	// stub hub instead.
	t.Setenv(config.HubURLEnv, url)
	cfg := &config.Config{HubEnabled: "on", HubKey: key}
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
	return s, a, stub
}

// sendChatFrame pushes one hub chat line to the instance's control stream —
// the frame the homebase writes when a room message has to reach this client.
func (sb *stubHomebase) sendChatFrame(t *testing.T, from, text, ts string) {
	t.Helper()
	frame := map[string]any{"type": "chat", "from": from, "text": text}
	if ts != "" {
		frame["ts"] = ts
	}
	data, err := json.Marshal(frame)
	if err != nil {
		t.Fatalf("marshal chat frame: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		sb.mu.Lock()
		conn := sb.controlConn
		sb.mu.Unlock()
		if conn != nil {
			if _, err := conn.Write(append(data, '\n')); err != nil {
				t.Fatalf("write chat frame: %v", err)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("stub homebase: the instance never opened a control stream")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestConcentratorInboundChatQueuesUserTurn is the inbound fast track: a chat
// line on the control stream becomes a queued USER item on the session (so the
// UI's queue state carries it), and the delivery worker drains it as a turn
// whose user message is the `[hub chat] <from>: <text>` text.
func TestConcentratorInboundChatQueuesUserTurn(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a, stub := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	rt, ok := s.registry.get(a.SessionID)
	if !ok {
		t.Fatal("the default session runtime is not registered")
	}
	// Hold the turn lock so the delivery worker parks: the queue state is then
	// observable exactly as an attached client would see it.
	rt.turnMu.Lock()

	const want = "[hub chat] alice@example.com: hello from the room"
	sb.sendChatFrame(t, "alice@example.com", "hello from the room", "2024-05-01T10:00:00Z")

	waitForCond(t, 5*time.Second, func() bool {
		items := rt.queueItems()
		return len(items) == 1 && items[0].Text == want
	})
	if queue := rt.queueItems(); queue[0].ID == "" {
		t.Fatal("the queued hub chat item has no id: the client could not render its bubble")
	}

	// Let the queue drain: the delivered turn runs the [hub chat] text as an
	// ordinary user message.
	rt.releaseTurn()
	stub.waitBlocked(1)
	found := false
	for _, m := range a.SnapshotMessages() {
		if m.Role == "user" && m.Content == want {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("the delivered turn did not carry the hub chat text %q: %+v", want, a.SnapshotMessages())
	}
	if got := rt.userDeliveries.Load(); got != 1 {
		t.Fatalf("user deliveries = %d, want 1 (the hub chat runs as a user turn)", got)
	}

	// Release the turn and let the worker settle before the server teardown.
	stub.releaseN(1)
	waitForCond(t, 10*time.Second, func() bool {
		active, _ := rt.turnState()
		return !active
	})
}

// TestConcentratorInboundChatBuffersForRead pins the ring buffer behind
// hub_chat action=read: every inbound line is remembered (with the "hub"
// sender fallback and a receive time when the frame carries none) even when a
// session is also being handed the message.
func TestConcentratorInboundChatBuffersForRead(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a, _ := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	rt, ok := s.registry.get(a.SessionID)
	if !ok {
		t.Fatal("the default session runtime is not registered")
	}
	rt.turnMu.Lock()
	defer rt.releaseTurn()

	sb.sendChatFrame(t, "alice@example.com", "first", "2024-05-01T10:00:00Z")
	sb.sendChatFrame(t, "", "anyone home?", "")
	sb.sendChatFrame(t, "work laptop", "third", "2024-05-01T10:00:02Z")

	waitForCond(t, 5*time.Second, func() bool {
		return len(a.HubChat().RecentChat(0)) == 3
	})
	msgs := a.HubChat().RecentChat(10)
	if msgs[0].From != "alice@example.com" || msgs[0].Text != "first" || msgs[0].TS != "2024-05-01T10:00:00Z" {
		t.Fatalf("message 0 = %+v, want the frame's from/text/ts verbatim", msgs[0])
	}
	if msgs[1].From != "hub" {
		t.Fatalf("message 1 from = %q, want the hub fallback for an empty sender", msgs[1].From)
	}
	if _, err := time.Parse(time.RFC3339, msgs[1].TS); err != nil {
		t.Fatalf("message 1 ts = %q, want the receive time in RFC3339: %v", msgs[1].TS, err)
	}
	if msgs[2].From != "work laptop" || msgs[2].Text != "third" {
		t.Fatalf("message 2 = %+v, want the oldest-first order preserved", msgs[2])
	}

	// The empty sender also reaches the queued turn as "hub".
	waitForCond(t, 5*time.Second, func() bool {
		for _, it := range rt.queueItems() {
			if it.Text == "[hub chat] hub: anyone home?" {
				return true
			}
		}
		return false
	})
}

// TestHubChatRingBufferCap pins the buffer bounds the read action quantifies
// against: the newest concentratorChatRing messages survive and the read limit
// slices from the newest end.
func TestHubChatRingBufferCap(t *testing.T) {
	var ring hubChatRing
	for i := range concentratorChatRing + 10 {
		ring.append(agent.HubChatMessage{From: "a", Text: strconv.Itoa(i)})
	}
	tests := []struct {
		name      string
		limit     int
		wantLen   int
		wantFirst string
		wantLast  string
	}{
		{name: "everything held", limit: 0, wantLen: concentratorChatRing, wantFirst: "10", wantLast: "59"},
		{name: "oversized limit returns the buffer", limit: 999, wantLen: concentratorChatRing, wantFirst: "10", wantLast: "59"},
		{name: "a small limit takes the newest", limit: 3, wantLen: 3, wantFirst: "57", wantLast: "59"},
		{name: "the exact buffer size", limit: concentratorChatRing, wantLen: concentratorChatRing, wantFirst: "10", wantLast: "59"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ring.recent(tt.limit)
			if len(got) != tt.wantLen {
				t.Fatalf("recent(%d) returned %d messages, want %d", tt.limit, len(got), tt.wantLen)
			}
			if got[0].Text != tt.wantFirst || got[len(got)-1].Text != tt.wantLast {
				t.Fatalf("recent(%d) = [%s … %s], want [%s … %s]",
					tt.limit, got[0].Text, got[len(got)-1].Text, tt.wantFirst, tt.wantLast)
			}
		})
	}
}

// TestHubChatToolGatedOnHubEnabled pins the gate: the hub_chat tool exists
// exactly while the hub is enabled. A web host with the hub off never shows
// the tool to the model (it used to be installed on every web session), and a
// live toggle adds it to the existing session and to sessions created later —
// and takes it away again when the hub is turned off.
func TestHubChatToolGatedOnHubEnabled(t *testing.T) {
	dir := t.TempDir()
	exec := agent.NewExecutor(dir)
	stub := newBlockingStub()
	ctxMgr := contextmgr.NewManager(stub, contextmgr.Settings{ContextLimit: testContextLimit})
	a := agent.NewAgent(stub, exec, ctxMgr)
	a.SessionStore = session.NewStoreWithOptions(true, session.StoreOptions{})
	s := newTestServer(t, a, &config.Config{}) // hub off: the default for a plain web host

	hasTool := func(ag *agent.Agent) bool {
		_, ok := ag.AllowedToolNames()["hub_chat"]
		return ok
	}

	// Off: no link, no tool — on the initial agent and on a session created now.
	if a.HubChat() != nil || hasTool(a) {
		t.Fatal("hub_chat is installed with the hub disabled")
	}
	fresh := s.ws.NewSessionAgent(nil, session.NewID())
	if fresh.HubChat() != nil || hasTool(fresh) {
		t.Fatal("a session created with the hub disabled got the hub_chat tool")
	}

	// Enable live (the settings toggle path: runtime config + applyConcentratorLive).
	// No key, so startConcentrator reports "no key" and dials nothing.
	live := s.ws.GetRuntimeConfig()
	live.HubEnabled = "on"
	s.ws.SetRuntimeConfig(live)
	s.applyConcentratorLive()

	if a.HubChat() == nil || !hasTool(a) {
		t.Fatal("enabling the hub live did not add hub_chat to the live session")
	}
	if later := s.ws.NewSessionAgent(nil, session.NewID()); later.HubChat() == nil || !hasTool(later) {
		t.Fatal("a session created after the hub was enabled got no hub_chat tool")
	}

	// Disable live: the tool goes away again everywhere.
	live = s.ws.GetRuntimeConfig()
	live.HubEnabled = "off"
	s.ws.SetRuntimeConfig(live)
	s.applyConcentratorLive()

	if a.HubChat() != nil || hasTool(a) {
		t.Fatal("disabling the hub live left hub_chat on the live session")
	}
	if gone := s.ws.NewSessionAgent(nil, session.NewID()); gone.HubChat() != nil || hasTool(gone) {
		t.Fatal("a session created after the hub was disabled got the hub_chat tool")
	}
}

// TestConcentratorHubChatSend pins the outbound half: the web host installs the
// hub chat link on its session agents (so the hub_chat tool exists), and a
// send writes exactly one `{"type":"chat","text":"…"}` line on the control
// stream — nothing else, no envelope extras.
func TestConcentratorHubChatSend(t *testing.T) {
	// The wire shape itself: the struct must marshal to the two fields the
	// homebase reads, in the contract's field names.
	raw, err := json.Marshal(concentratorChatOut{Type: "chat", Text: "hi there"})
	if err != nil {
		t.Fatalf("marshal chat line: %v", err)
	}
	if got, want := string(raw), `{"type":"chat","text":"hi there"}`; got != want {
		t.Fatalf("chat line = %s, want %s", got, want)
	}

	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a, _ := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)

	// The link is installed on the session agent, which is what makes the
	// hub_chat tool exist at all.
	if a.HubChat() == nil {
		t.Fatal("the web host did not install the hub chat link on its session agent")
	}
	if _, ok := a.AllowedToolNames()["hub_chat"]; !ok {
		t.Fatal("hub_chat is not in the session's allowed tools")
	}

	if err := a.HubChat().SendChat("hello from gogen"); err != nil {
		t.Fatalf("SendChat: %v", err)
	}
	line := sb.waitLine(t, "chat", 5*time.Second)
	if got := line["text"]; got != "hello from gogen" {
		t.Fatalf("chat line text = %v, want the sent message", got)
	}
	if len(line) != 2 {
		t.Fatalf("chat line = %v, want exactly the type and text fields", line)
	}
}

// TestConcentratorHubChatSendOffline pins the actionable failure: with no
// tunnel up — never configured, or closed by the kill switch — a send is an
// error naming the problem, never a silent drop and never a buffered message
// that would arrive minutes late.
func TestConcentratorHubChatSendOffline(t *testing.T) {
	tests := []struct {
		name  string
		start func(t *testing.T, dir string) (*Server, *agent.Agent)
	}{
		{
			name: "the hub is not configured",
			start: func(t *testing.T, dir string) (*Server, *agent.Agent) {
				s, a, _ := newChatConcentratorServer(t, dir, "", "")
				return s, a
			},
		},
		{
			name: "the tunnel was disconnected",
			start: func(t *testing.T, dir string) (*Server, *agent.Agent) {
				sb := newStubHomebase(t, nil)
				s, a, _ := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
				waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
				s.disconnectConcentrator()
				return s, a
			},
		},
		{
			name: "a control stream that never opened",
			start: func(t *testing.T, dir string) (*Server, *agent.Agent) {
				sb := newStubHomebase(t, nil)
				s, a, _ := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
				waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
				// The host is up but its control stream is gone (the tunnel is
				// being torn down): a send must not pretend it succeeded.
				s.concentrator.mu.Lock()
				s.concentrator.control = nil
				s.concentrator.mu.Unlock()
				return s, a
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, a := tt.start(t, t.TempDir())
			if a.HubChat() == nil {
				t.Fatal("the hub chat link must be installed even while the tunnel is down")
			}
			err := a.HubChat().SendChat("hello")
			if err == nil {
				t.Fatal("SendChat succeeded with no tunnel up")
			}
			if !strings.Contains(err.Error(), "the hub is not connected") {
				t.Fatalf("error = %v, want it to say the hub is not connected", err)
			}
		})
	}
}

// addSecondChatSession registers a second, independent session runtime on s.
func addSecondChatSession(t *testing.T, s *Server, dir, id string) *sessionRuntime {
	t.Helper()
	stub := newBlockingStub()
	other := agent.NewAgent(stub, agent.NewExecutor(dir), contextmgr.NewManager(stub, contextmgr.Settings{ContextLimit: testContextLimit}))
	other.SetSessionID(id)
	rt := newWorkspaceRuntime(other, s.ws)
	s.registry.register(other.SessionID, rt)
	return rt
}

// TestHubChatTargetSessionRule pins the delivery rule: the session a user is
// looking at (an attached viewer) wins even when another session was more
// recently active; with nobody viewing anything the most recently active
// registered session gets the message; a subagent child never does.
func TestHubChatTargetSessionRule(t *testing.T) {
	tests := []struct {
		name string
		// want selects the expected session id given the default and the
		// second session's ids.
		want func(def, second string) string
		// setup wires the runtimes; it runs after the second session exists.
		setup func(t *testing.T, rt1, rt2 *sessionRuntime)
	}{
		{
			name:  "nothing has happened: the default session",
			setup: func(*testing.T, *sessionRuntime, *sessionRuntime) {},
			want:  func(def, _ string) string { return def },
		},
		{
			name: "the most recently active session wins with no viewers",
			setup: func(t *testing.T, _ *sessionRuntime, rt2 *sessionRuntime) {
				rt2.touchActivity()
			},
			want: func(_, second string) string { return second },
		},
		{
			name: "a viewed session wins over a more recent idle one",
			setup: func(t *testing.T, rt1, rt2 *sessionRuntime) {
				if !rt2.attach(&wsConn{}) {
					t.Fatal("attach to the second session was refused")
				}
				time.Sleep(2 * time.Millisecond)
				// The default session is the more recently active of the two,
				// but nobody is looking at it: the viewed pane still wins.
				rt1.touchActivity()
			},
			want: func(_, second string) string { return second },
		},
		{
			name: "the newest viewed session wins when two are viewed",
			setup: func(t *testing.T, rt1, rt2 *sessionRuntime) {
				if !rt1.attach(&wsConn{}) || !rt2.attach(&wsConn{}) {
					t.Fatal("attach was refused")
				}
				rt1.touchActivity()
			},
			want: func(def, _ string) string { return def },
		},
		{
			name: "a subagent child is never a chat target",
			setup: func(t *testing.T, _ *sessionRuntime, rt2 *sessionRuntime) {
				rt2.nested = true
				rt2.parentID = "parent"
				if !rt2.attach(&wsConn{}) {
					t.Fatal("attach to the nested runtime was refused")
				}
				rt2.touchActivity()
			},
			want: func(def, _ string) string { return def },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			stub := newBlockingStub()
			s, a, _ := newContinuationServer(t, stub, dir)
			rt1, ok := s.registry.get(a.SessionID)
			if !ok {
				t.Fatal("the default session runtime is not registered")
			}
			rt2 := addSecondChatSession(t, s, dir, "second-session")
			tt.setup(t, rt1, rt2)

			got := s.hubChatTargetSession()
			if got == nil {
				t.Fatal("no session was selected")
			}
			if want := tt.want(a.SessionID, rt2.agent.SessionID); got.agent.SessionID != want {
				t.Fatalf("selected session %q, want %q", got.agent.SessionID, want)
			}
		})
	}

	t.Run("no session at all selects nothing", func(t *testing.T) {
		dir := t.TempDir()
		s, a, _ := newContinuationServer(t, newBlockingStub(), dir)
		s.registry.remove(a.SessionID)
		if got := s.hubChatTargetSession(); got != nil {
			t.Fatalf("selected %q with an empty registry", got.agent.SessionID)
		}
	})
}

// TestConcentratorInboundChatNoSessionDrops pins the fallback: a chat line that
// arrives with no live session at all is logged and dropped, but it is still
// buffered — the next hub_chat action=read can still see it.
func TestConcentratorInboundChatNoSessionDrops(t *testing.T) {
	sb := newStubHomebase(t, nil)
	dir := t.TempDir()
	s, a, _ := newChatConcentratorServer(t, dir, sb.URL(), "gb_keyid_secret")
	waitConcentratorState(t, s, ConcentratorStateConnected, 10*time.Second)
	s.registry.remove(a.SessionID)

	sb.sendChatFrame(t, "alice@example.com", "nobody is home", "2024-05-01T10:00:00Z")
	waitForCond(t, 5*time.Second, func() bool {
		return len(a.HubChat().RecentChat(0)) == 1
	})
	if got := a.HubChat().RecentChat(1); got[0].Text != "nobody is home" {
		t.Fatalf("buffered message = %+v, want the dropped line", got[0])
	}
}
