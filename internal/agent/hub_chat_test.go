package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	llmtest "gogen/internal/llm/llmtest"
)

// fakeHubChat is a HubChat test double: it records what the tool sent and
// returns the canned inbound buffer (or a canned send error).
type fakeHubChat struct {
	sent      []string
	sendErr   error
	msgs      []HubChatMessage
	lastLimit int
}

func (f *fakeHubChat) SendChat(text string) error {
	if f.sendErr != nil {
		return f.sendErr
	}
	f.sent = append(f.sent, text)
	return nil
}

func (f *fakeHubChat) RecentChat(limit int) []HubChatMessage {
	f.lastLimit = limit
	msgs := f.msgs
	if limit > 0 && len(msgs) > limit {
		msgs = msgs[len(msgs)-limit:]
	}
	return append([]HubChatMessage(nil), msgs...)
}

// newHubChatTestAgent builds a bare agent with the given hub chat link
// installed (nil leaves the tool out of the registry).
func newHubChatTestAgent(t *testing.T, chat HubChat) *Agent {
	t.Helper()
	a := NewAgent(llmtest.NewMockProvider(), NewExecutor(t.TempDir()), nil)
	a.SetHubChat(chat)
	return a
}

// TestHubChatToolSend pins action=send: the happy path writes the text
// verbatim, and every refusal (missing/blank text, oversized text, offline
// tunnel, unknown action) is an actionable tool error rather than a silent
// drop.
func TestHubChatToolSend(t *testing.T) {
	offline := errors.New("homebase is not connected — the concentrator tunnel is down")
	tests := []struct {
		name     string
		args     map[string]any
		sendErr  error
		wantErr  string
		wantSent []string
	}{
		{
			name:     "sends the text verbatim",
			args:     map[string]any{"action": "send", "text": "hello from the laptop"},
			wantSent: []string{"hello from the laptop"},
		},
		{
			name:    "empty text is refused",
			args:    map[string]any{"action": "send", "text": ""},
			wantErr: "requires non-empty text",
		},
		{
			name:    "blank text is refused",
			args:    map[string]any{"action": "send", "text": "   \n\t "},
			wantErr: "requires non-empty text",
		},
		{
			name:    "missing text argument is refused",
			args:    map[string]any{"action": "send"},
			wantErr: `missing required argument "text"`,
		},
		{
			name: "the 8000 character boundary is accepted",
			args: map[string]any{"action": "send", "text": strings.Repeat("a", hubChatMaxText)},
			// The sent text is asserted by length below; the table's
			// wantSent cannot carry an 8 kB literal.
		},
		{
			name:    "one character over the cap is refused",
			args:    map[string]any{"action": "send", "text": strings.Repeat("a", hubChatMaxText+1)},
			wantErr: "too long",
		},
		{
			name:    "the cap counts characters, not bytes",
			args:    map[string]any{"action": "send", "text": strings.Repeat("é", hubChatMaxText)},
			wantErr: "",
		},
		{
			name:    "an offline tunnel is reported verbatim",
			args:    map[string]any{"action": "send", "text": "nobody is listening"},
			sendErr: offline,
			wantErr: "homebase is not connected",
		},
		{
			name:    "missing action is refused",
			args:    map[string]any{},
			wantErr: `missing required argument "action"`,
		},
		{
			name:    "unknown action is refused",
			args:    map[string]any{"action": "shout", "text": "hi"},
			wantErr: `unknown hub_chat action "shout"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chat := &fakeHubChat{sendErr: tt.sendErr}
			a := newHubChatTestAgent(t, chat)
			out, err := handleHubChat(context.Background(), a, tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
				}
				if len(chat.sent) != 0 {
					t.Fatalf("a refused send still wrote to the hub: %q", chat.sent)
				}
				return
			}
			if err != nil {
				t.Fatalf("handleHubChat: %v", err)
			}
			if !strings.Contains(out, "Sent") {
				t.Fatalf("result = %q, want a confirmation", out)
			}
			switch {
			case tt.wantSent != nil:
				if len(chat.sent) != 1 || chat.sent[0] != tt.wantSent[0] {
					t.Fatalf("sent = %q, want %q", chat.sent, tt.wantSent)
				}
			default:
				// The cap boundary cases: the text must arrive intact, so a
				// byte-counting cap would have refused the multi-byte one.
				want := tt.args["text"].(string)
				if len(chat.sent) != 1 || chat.sent[0] != want {
					t.Fatalf("sent %d messages, want the %d-character text intact", len(chat.sent), len([]rune(want)))
				}
			}
		})
	}
}

// TestHubChatToolRead pins action=read: the buffered messages come back one
// per line as "from: text (time)", an empty sender falls back to "hub", and
// the limit is defaulted and capped so a model cannot ask for the whole
// buffer.
func TestHubChatToolRead(t *testing.T) {
	tests := []struct {
		name      string
		limit     any
		msgs      []HubChatMessage
		wantOut   string
		wantLimit int
	}{
		{
			name:      "empty buffer",
			msgs:      nil,
			wantOut:   "No hub chat messages received yet.",
			wantLimit: hubChatReadDefault,
		},
		{
			name: "messages render one per line",
			msgs: []HubChatMessage{
				{From: "alice@example.com", Text: "hello", TS: "2024-05-01T10:00:00Z"},
				{From: "work laptop", Text: "on my way", TS: "2024-05-01T10:00:05Z"},
			},
			wantOut:   "alice@example.com: hello (2024-05-01T10:00:00Z)\nwork laptop: on my way (2024-05-01T10:00:05Z)",
			wantLimit: hubChatReadDefault,
		},
		{
			name:      "an empty sender falls back to hub",
			msgs:      []HubChatMessage{{From: "", Text: "anyone home?", TS: "2024-05-01T10:00:00Z"}},
			wantOut:   "hub: anyone home? (2024-05-01T10:00:00Z)",
			wantLimit: hubChatReadDefault,
		},
		{
			name:  "limit is passed through",
			limit: float64(2),
			msgs: []HubChatMessage{
				{From: "a", Text: "first", TS: "2024-05-01T10:00:00Z"},
				{From: "b", Text: "second", TS: "2024-05-01T10:00:01Z"},
				{From: "c", Text: "third", TS: "2024-05-01T10:00:02Z"},
			},
			wantOut:   "b: second (2024-05-01T10:00:01Z)\nc: third (2024-05-01T10:00:02Z)",
			wantLimit: 2,
		},
		{
			name:      "an oversized limit is capped",
			limit:     float64(500),
			msgs:      []HubChatMessage{{From: "a", Text: "hi", TS: "2024-05-01T10:00:00Z"}},
			wantOut:   "a: hi (2024-05-01T10:00:00Z)",
			wantLimit: hubChatReadMax,
		},
		{
			name:      "a non-positive limit falls back to the default",
			limit:     float64(0),
			msgs:      []HubChatMessage{{From: "a", Text: "hi", TS: "2024-05-01T10:00:00Z"}},
			wantOut:   "a: hi (2024-05-01T10:00:00Z)",
			wantLimit: hubChatReadDefault,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			chat := &fakeHubChat{msgs: tt.msgs}
			a := newHubChatTestAgent(t, chat)
			args := map[string]any{"action": "read"}
			if tt.limit != nil {
				args["limit"] = tt.limit
			}
			out, err := handleHubChat(context.Background(), a, args)
			if err != nil {
				t.Fatalf("handleHubChat: %v", err)
			}
			if out != tt.wantOut {
				t.Fatalf("result =\n%q\nwant\n%q", out, tt.wantOut)
			}
			if chat.lastLimit != tt.wantLimit {
				t.Fatalf("RecentChat limit = %d, want %d", chat.lastLimit, tt.wantLimit)
			}
		})
	}

	t.Run("a non-integer limit is refused", func(t *testing.T) {
		a := newHubChatTestAgent(t, &fakeHubChat{})
		_, err := handleHubChat(context.Background(), a, map[string]any{"action": "read", "limit": "many"})
		if err == nil || !strings.Contains(err.Error(), "integer") {
			t.Fatalf("error = %v, want an integer-argument error", err)
		}
	})
}

// TestHubChatToolGating pins the availability rule: the tool exists only while
// a HubChat link is installed (a host with a homebase tunnel), and it is not
// exposed in plan mode — send posts a message out of this machine.
func TestHubChatToolGating(t *testing.T) {
	t.Run("no link, no tool", func(t *testing.T) {
		a := newHubChatTestAgent(t, nil)
		if a.HubChat() != nil {
			t.Fatal("HubChat() should be nil without a link")
		}
		if _, ok := a.AllowedToolNames()["hub_chat"]; ok {
			t.Fatal("hub_chat must not be offered without a hub chat link")
		}
		if _, err := handleHubChat(context.Background(), a, map[string]any{"action": "send", "text": "hi"}); err == nil {
			t.Fatal("handleHubChat should refuse without a link")
		}
	})

	t.Run("installed link exposes the tool", func(t *testing.T) {
		a := newHubChatTestAgent(t, &fakeHubChat{})
		if a.HubChat() == nil {
			t.Fatal("HubChat() should return the installed link")
		}
		if _, ok := a.AllowedToolNames()["hub_chat"]; !ok {
			t.Fatal("hub_chat is missing from the allowed tools with a link installed")
		}
		if _, ok := a.featureToolFor("hub_chat"); !ok {
			t.Fatal("hub_chat is not routed as a feature tool")
		}
	})

	t.Run("plan mode refuses it", func(t *testing.T) {
		a := newHubChatTestAgent(t, &fakeHubChat{})
		a.Mode = ModePlan
		if _, ok := a.AllowedToolNames()["hub_chat"]; ok {
			t.Fatal("hub_chat must not be allowed in plan mode")
		}
		if _, ok := a.featureToolFor("hub_chat"); !ok {
			t.Fatal("the routing table should still know hub_chat (the plan-mode gate refuses it)")
		}
	})

	t.Run("detaching removes it again", func(t *testing.T) {
		a := newHubChatTestAgent(t, &fakeHubChat{})
		a.SetHubChat(nil)
		if _, ok := a.AllowedToolNames()["hub_chat"]; ok {
			t.Fatal("hub_chat survived detaching the link")
		}
	})
}
