package agent

import (
	"context"
	"fmt"
	"strings"

	"gogen/internal/llm"
)

// Hub chat: the chat room the homebase (concentrator) host keeps for its
// clients (see internal/server/concentrator_chat.go for the host half).
//
// The room lives on the homebase, so the agent cannot reach it on its own: the
// host installs a HubChat link (SetHubChat) and the hub_chat tool is exposed
// only while one is installed. A TUI/CLI host never installs one, so the tool
// does not exist there at all — exactly like the board tool without a board
// manager. The web host installs it only while the hub is enabled (its enable
// switch, not the tunnel's connected state), so a host with the hub off shows
// the model no hub tool at all. While the hub is on but the tunnel is down the
// tool stays and a send reports the disconnect (a clear, actionable error,
// never a silent drop).
//
// Inbound messages do NOT arrive here: the host queues them into the session
// the user is looking at as an ordinary user turn prefixed `[hub chat]`.

// Bounds for the hub_chat tool. The check happens here so an oversized message
// is refused with an explanation before anything is written to the tunnel.
const (
	// hubChatMaxText is the longest chat message the tool will send.
	hubChatMaxText = 8000
	// hubChatReadDefault is how many buffered messages action=read returns
	// when the model does not say.
	hubChatReadDefault = 20
	// hubChatReadMax caps action=read: the host's ring buffer is smaller, so
	// a larger request would just return everything.
	hubChatReadMax = 50
)

// HubChatMessage is one inbound hub chat message as this instance received it.
type HubChatMessage struct {
	// From is the sender the homebase reported: a peer client's name or an
	// account email ("hub" when the frame carried none).
	From string
	// Text is the message body.
	Text string
	// TS is when the homebase sent it (RFC3339), or the receive time when the
	// frame carried no timestamp.
	TS string
}

// HubChat is the host's link to the homebase hub chat room: the wire a message
// goes out on and the buffer of the messages that came in. A host without a
// homebase tunnel leaves it uninstalled.
type HubChat interface {
	// SendChat writes one chat message to the room. It returns an error when
	// the tunnel is down or the write fails; the caller surfaces that to the
	// model verbatim.
	SendChat(text string) error
	// RecentChat returns at most limit buffered inbound messages, oldest
	// first.
	RecentChat(limit int) []HubChatMessage
}

// hubChatBox holds an installed HubChat behind the atomic pointer: an
// interface value is not a pointer type, so a box keeps the install atomic
// (the tool gate reads it on every tool round, the host installs it at session
// construction).
type hubChatBox struct{ chat HubChat }

// hubChatToolDef is the LLM-facing schema for the hub_chat tool. Constant (no
// live inputs), so it is frozen in featuretool_defs.go and keeps the provider
// prompt prefix byte-stable.
func hubChatToolDef() llm.Tool {
	return toolDef("hub_chat",
		"Hub chat: talk to the other computers and people in this hub account's chat room. "+
			"action=send posts text to the room (required non-empty text, max 8000 characters) and needs "+
			"the hub tunnel connected; the other clients in the room see the message, not you. "+
			"action=read returns the most recent messages this instance received, one per line as "+
			"`from: text (time)`. Messages from the room also arrive as user turns prefixed `[hub chat]`.",
		toolSchema(
			map[string]any{
				"action": toolPropEnum("string", []string{"send", "read"}, "Hub chat action"),
				"text":   toolProp("string", "Message to send into the room (action=send)"),
				"limit":  toolProp("integer", "How many buffered messages to return (action=read, default 20, max 50)"),
			},
			"action",
		),
	)
}

// handleHubChat executes a hub_chat tool call. Reachable only while a HubChat
// link is installed (featureTools gates on HubChat), so the nil-guard is the
// only availability check needed here.
func handleHubChat(_ context.Context, a *Agent, args map[string]any) (string, error) {
	chat := a.HubChat()
	if chat == nil {
		return "", fmt.Errorf("hub chat is not available: this host is not connected to the hub")
	}
	action, err := stringArg(args, "action")
	if err != nil {
		return "", err
	}
	switch action {
	case "send":
		text, err := stringArg(args, "text")
		if err != nil {
			return "", err
		}
		if strings.TrimSpace(text) == "" {
			return "", fmt.Errorf("hub_chat action=send requires non-empty text")
		}
		if n := len([]rune(text)); n > hubChatMaxText {
			return "", fmt.Errorf("hub chat message is too long (%d characters, max %d)", n, hubChatMaxText)
		}
		if err := chat.SendChat(text); err != nil {
			return "", err
		}
		return fmt.Sprintf("Sent %d characters to the hub chat room.", len([]rune(text))), nil
	case "read":
		limit, err := intArgOptional(args, "limit")
		if err != nil {
			return "", err
		}
		if limit <= 0 {
			limit = hubChatReadDefault
		}
		if limit > hubChatReadMax {
			limit = hubChatReadMax
		}
		msgs := chat.RecentChat(limit)
		if len(msgs) == 0 {
			return "No hub chat messages received yet.", nil
		}
		var b strings.Builder
		for _, m := range msgs {
			fmt.Fprintf(&b, "%s: %s (%s)\n", hubChatDisplayFrom(m.From), m.Text, m.TS)
		}
		return strings.TrimRight(b.String(), "\n"), nil
	default:
		return "", fmt.Errorf("unknown hub_chat action %q (want send or read)", action)
	}
}

// hubChatDisplayFrom falls back to "hub" for a message the homebase forwarded
// without a sender: the line stays readable instead of starting with ": ".
func hubChatDisplayFrom(from string) string {
	if strings.TrimSpace(from) == "" {
		return "hub"
	}
	return from
}

// SetHubChat installs the host's link to the homebase hub chat room (nil
// detaches). The hub_chat tool exists only while a link is installed, so the
// web server installs it on every session agent; TUI/CLI hosts never do.
func (a *Agent) SetHubChat(h HubChat) {
	if h == nil {
		a.hubChat.Store(nil)
	} else {
		a.hubChat.Store(&hubChatBox{chat: h})
	}
	a.noteToolsChanged()
}

// HubChat returns the installed hub chat link, or nil when this host has no
// homebase.
func (a *Agent) HubChat() HubChat {
	box := a.hubChat.Load()
	if box == nil {
		return nil
	}
	return box.chat
}
