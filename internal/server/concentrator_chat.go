package server

import (
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"gogen/internal/agent"
)

// Hub chat over the tunnel's control stream.
//
// The homebase keeps a chat room per client account. On the control stream
// (the yamux stream the instance opens after hello_ok — the one that already
// carries the stats heartbeat, the turn/approval events and the homebase's
// `bye` frames) chat is two more JSON lines:
//
//	instance → hub   {"type":"chat","text":"…"}
//	hub → instance   {"type":"chat","from":"<client name | account email>","text":"…","ts":"<RFC3339>"}
//
// Outbound: the hub_chat agent tool (agent/hub_chat.go) calls SendChat, which
// writes one line on the live control stream. No tunnel means no line, and the
// tool reports that to the model instead of dropping the message.
//
// Inbound: the control reader hands the frame to deliverHubChat, which queues
// it into a session as an ordinary USER message — the same path a message the
// user typed into a busy session takes (enqueueUserTurn). The agent therefore
// gets its turn at the next idle boundary, and every attached client renders
// the queued bubble from the queue broadcast that path already sends. The
// message is also kept in a small per-process ring buffer for the tool's
// `read` action, so an inbound line is never lost just because nobody was
// looking at a session.

const (
	// concentratorChatRing is how many inbound chat messages the instance
	// keeps for hub_chat action=read (oldest dropped past the cap).
	concentratorChatRing = 50
	// concentratorChatMaxText bounds one chat message in either direction.
	// An oversized outbound message is refused by the tool; an oversized
	// inbound one is truncated rather than queued whole.
	concentratorChatMaxText = 8000
	// concentratorChatFromLimit caps the sender name a frame carries.
	concentratorChatFromLimit = 80
	// concentratorChatTSLimit caps the timestamp string a frame carries.
	concentratorChatTSLimit = 40
)

// concentratorChatOut is the instance's chat line on the control stream: the
// exact wire shape the homebase expects, nothing else.
type concentratorChatOut struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// errConcentratorOffline is what hub_chat action=send reports while no tunnel
// is up. It is actionable on purpose: the model can tell the user how to fix
// it instead of guessing.
var errConcentratorOffline = errors.New("the hub is not connected — the hub tunnel is down; enable it in the Hub settings tab and wait for the tunnel to come up")

// hubChatRing is the per-process buffer of inbound chat messages (oldest
// first). Its mutex is a LEAF lock: it guards the slice below and nothing else
// is taken while holding it (the control reader appends, any session's tool
// call reads).
type hubChatRing struct {
	mu   sync.Mutex
	msgs []agent.HubChatMessage
}

// append records one inbound message, dropping the oldest past the cap.
func (r *hubChatRing) append(m agent.HubChatMessage) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, m)
	if len(r.msgs) > concentratorChatRing {
		// Copy into a fresh slice so the dropped messages (and their text) are
		// not kept reachable through the backing array.
		r.msgs = append([]agent.HubChatMessage(nil), r.msgs[len(r.msgs)-concentratorChatRing:]...)
	}
}

// recent returns at most limit messages, oldest first (limit <= 0 or larger
// than the buffer returns everything held).
func (r *hubChatRing) recent(limit int) []agent.HubChatMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	msgs := r.msgs
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return append([]agent.HubChatMessage(nil), msgs...)
}

// serverHubChat is the web host's agent.HubChat: the link the hub_chat tool
// talks through. It holds the server so the tool always sees the CURRENT
// control stream — opening, closing or re-dialing the tunnel needs no re-wire.
type serverHubChat struct{ s *Server }

// SendChat writes one chat line to the live control stream.
func (h serverHubChat) SendChat(text string) error {
	return h.s.sendConcentratorChat(text)
}

// RecentChat returns the last limit inbound chat messages this instance
// received, oldest first.
func (h serverHubChat) RecentChat(limit int) []agent.HubChatMessage {
	return h.s.concentrator.chat.recent(limit)
}

// hubChatEnabled reports whether the hub is enabled for this run: the
// persisted hub_enabled toggle, or a --hub / GOGEN_HUB override. It is the one
// gate for the hub_chat tool — the same rule the tunnel host itself follows
// (config.HubActive), so the tool exists exactly while the hub does.
func (s *Server) hubChatEnabled() bool {
	if s == nil || s.ws == nil {
		return false
	}
	cfg := s.ws.GetRuntimeConfig()
	return cfg.HubActive()
}

// installHubChat installs the hub chat link — or clears it — on the initial
// agent, on the workspace (for sessions created later) and on every live
// runtime, following the hub enable switch.
//
// The tool exists only while the hub is enabled: a host with the hub off keeps
// hub_chat out of the model's tool set entirely, instead of advertising a tool
// that can only say "not connected". While the hub is on but the tunnel is
// down the tool stays and its send reports the disconnect (errConcentratorOffline),
// which is actionable. The link is a pointer to the server, not a connection,
// so re-dialing needs no re-install; only the enable switch does.
func (s *Server) installHubChat() {
	if s == nil || s.ws == nil {
		return
	}
	var link agent.HubChat // nil interface when the hub is off
	if s.hubChatEnabled() {
		link = serverHubChat{s: s}
	}
	s.ws.SetHubChat(link)
	for _, rt := range s.registry.runtimes() {
		if rt != nil && rt.agent != nil {
			rt.agent.SetHubChat(link)
		}
	}
}

// sendConcentratorChat writes one `{"type":"chat","text":"…"}` line on the
// live control stream. With no tunnel up — disabled, retrying, killed — it
// returns errConcentratorOffline and nothing is written: a chat message is not
// buffered for a later send, because a room message delivered minutes late
// reads as a reply to whatever is being discussed by then.
func (s *Server) sendConcentratorChat(text string) error {
	if s == nil {
		return errConcentratorOffline
	}
	if strings.TrimSpace(text) == "" {
		return errors.New("chat message is empty")
	}
	h := &s.concentrator
	h.mu.Lock()
	ctrl := h.control
	h.mu.Unlock()
	if ctrl == nil {
		return errConcentratorOffline
	}
	// writeLine bounds the write with concentratorControlWriteTimeout, so a
	// wedged peer cannot park the tool call; a write failure means the stream
	// is dead and the tunnel is (or is about to be) re-dialed.
	if err := ctrl.writeLine(concentratorChatOut{Type: "chat", Text: text}); err != nil {
		return fmt.Errorf("%w: %v", errConcentratorOffline, err)
	}
	return nil
}

// deliverHubChat handles one inbound chat frame: it is buffered for the read
// action and queued into a session as a user turn.
//
// Which session: the one a user is currently looking at — a runtime with at
// least one attached VIEWER (a pane open on some tab), preferring the most
// recently active of those; with nobody viewing anything, the most recently
// active registered session. Subagent children are never chat targets: their
// pane is a side panel, not the conversation the user is having. With no
// candidate at all the message is logged and dropped — the ring buffer still
// holds it for hub_chat action=read.
//
// The content is `[hub chat] <from>: <text>` and it goes through
// enqueueUserTurn, the same path a queued user message takes: the agent gets a
// turn at the next idle boundary, and that path's own queue_update broadcast
// gives every attached client the queued bubble. Nothing else is pushed — a
// separate notice would double-report the same message.
func (s *Server) deliverHubChat(from, text, ts string) {
	from = concentratorChatScrub(from, concentratorChatFromLimit)
	if from == "" {
		// The homebase forwards a peer's client name or account email; a frame
		// without one still reads as a line from the room itself.
		from = "hub"
	}
	text = concentratorChatClip(text, concentratorChatMaxText)
	if strings.TrimSpace(text) == "" {
		log.Printf("hub: dropped an empty hub chat message from %q", from)
		return
	}
	ts = concentratorChatScrub(ts, concentratorChatTSLimit)
	if ts == "" {
		ts = time.Now().UTC().Format(time.RFC3339)
	}
	s.concentrator.chat.append(agent.HubChatMessage{From: from, Text: text, TS: ts})

	rt := s.hubChatTargetSession()
	if rt == nil {
		log.Printf("hub: chat from %q dropped: no live session to deliver it to", from)
		return
	}
	// The queue id is generated by enqueueUserTurn (no client correlation id:
	// there is no optimistic bubble to reconcile).
	if !rt.enqueueUserTurn("", "[hub chat] "+from+": "+text, nil) {
		log.Printf("hub: chat from %q dropped in session %s: the user queue is full", from, rt.agent.SessionID)
	}
}

// hubChatTargetSession picks the session an inbound hub chat message belongs
// to (see deliverHubChat for the rule): the most recently active runtime with
// an attached viewer, else the most recently active registered non-nested
// runtime, else nil.
func (s *Server) hubChatTargetSession() *sessionRuntime {
	if s == nil || s.registry == nil {
		return nil
	}
	var viewed, newest *sessionRuntime
	var viewedAct, newestAct int64
	for _, rt := range s.registry.runtimes() {
		if rt == nil || rt.agent == nil || rt.nested {
			continue
		}
		// A runtime can be evicted between the snapshot and this read; an
		// evicted runtime is about to leave the registry either way, so skip
		// it rather than queue a turn nobody will ever run.
		if rt.evicted.Load() {
			continue
		}
		act := rt.activity()
		if rt.viewerCount() > 0 && (viewed == nil || act > viewedAct) {
			viewed, viewedAct = rt, act
		}
		if newest == nil || act > newestAct {
			newest, newestAct = rt, act
		}
	}
	if viewed != nil {
		return viewed
	}
	return newest
}

// concentratorChatClip bounds a chat text to max runes, marking a cut with an
// ellipsis so the reader can tell the message was shortened.
func concentratorChatClip(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}
	return string(runes[:max]) + "…"
}

// concentratorChatScrub trims a frame-supplied field (a sender name, a
// timestamp) to max runes and drops control characters, so an odd frame can
// never break the queued message's single-line shape.
func concentratorChatScrub(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			continue
		}
		if n >= max {
			break
		}
		b.WriteRune(r)
		n++
	}
	return strings.TrimSpace(b.String())
}
