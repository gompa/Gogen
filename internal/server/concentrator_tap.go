package server

import (
	"context"
	"strings"
)

// The homebase tunnel's notification tap (CONCENTRATOR_PLAN.md §3.4).
//
// The tunnel's control stream reports two things about the agent: that a turn
// ended, and that an approval is waiting. Both are derived from the frames the
// web UI already reacts to, through one non-blocking tap on
// sessionRuntime.broadcast — the single fan-out point for turn_end and for the
// two approval prompts.
//
// The tap runs while turnMu is held on the turn path (startTurn's defers, the
// approval broadcast), so it must never block: the event goes into a buffered
// channel and the oldest entry is dropped when it is full. A pump goroutine
// drains it onto the live control stream; while no tunnel is up, events simply
// fall out of the buffer.
//
// Nothing content-bearing leaves through here. An event carries the session
// id, a short user-assigned label (see concentratorSessionLabel — a label
// derived from the conversation is never sent) and the turn-failed boolean.
// Never prompt text, file contents, tool payloads, the web token or the API
// key.

// concentratorTapBuffer is the registry tap's queue depth. Two hops (registry
// tap → session queue) are each this deep, and both drop the oldest entry
// rather than wait, so a slow control stream can never apply backpressure to a
// turn.
const concentratorTapBuffer = 64

// tapTunnelEvent offers one broadcast to the tunnel's event tap. It is a
// no-op for every frame the control stream does not report, so the hot path
// costs one type switch.
func (rt *sessionRuntime) tapTunnelEvent(msg *WSMessage) {
	tap := rt.registryTunnelTap()
	if tap == nil || msg == nil || rt.agent == nil {
		return
	}
	switch msg.Type {
	case "response":
		// The UI's turn-error rule (components/app.js): a "response" frame
		// whose text starts with "Error:" before turn_end means the turn
		// failed. Remembered until the turn_end arrives.
		if strings.HasPrefix(msg.Content, "Error:") {
			rt.turnFailed.Store(true)
		}
	case "turn_end":
		sendDropOldest(tap, concentratorEvent{
			Kind:    "turn_end",
			Session: rt.agent.SessionID,
			Label:   concentratorSessionLabel(rt.agent),
			Error:   rt.turnFailed.Swap(false),
		})
	case "delete_approval", "command_approval":
		sendDropOldest(tap, concentratorEvent{
			Kind:    "approval",
			Session: rt.agent.SessionID,
			Label:   concentratorSessionLabel(rt.agent),
		})
	}
}

// registryTunnelTap returns the owning registry's tap channel (nil for a
// runtime built outside a registry, which the tests do).
func (rt *sessionRuntime) registryTunnelTap() chan concentratorEvent {
	if rt.registry == nil {
		return nil
	}
	return rt.registry.tunnelTap
}

// approvalCount returns the number of approvals waiting on this session. The
// stats line reports the total across every live session.
func (rt *sessionRuntime) approvalCount() int {
	rt.approvalMu.Lock()
	defer rt.approvalMu.Unlock()
	return len(rt.approvals)
}

// concentratorEventPump drains the registry tap onto the live control stream
// for as long as the tunnel loop runs. Without a tunnel there is nothing to
// pump, so the goroutine only exists while the host does.
func (s *Server) concentratorEventPump(ctx context.Context) {
	// The tap is one of the goroutines outside net/http (§2.4).
	defer recoverGoroutine("hub event tap")
	tap := s.registry.tunnelTap
	if tap == nil {
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-tap:
			s.pushConcentratorEvent(ev)
		}
	}
}
