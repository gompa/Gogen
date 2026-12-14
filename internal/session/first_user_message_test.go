package session

import (
	"encoding/json"
	"testing"

	"gogen/internal/llm"
)

// TestFirstUserMessageMatchesSessionLabel pins the streaming label decode
// against the full-list rule it replaces: the first user-role message with
// non-empty content, whatever precedes it in the transcript.
func TestFirstUserMessageMatchesSessionLabel(t *testing.T) {
	tests := []struct {
		name     string
		messages []llm.Message
		want     string // "" means no usable message
	}{
		{
			name:     "first message is the label",
			messages: []llm.Message{{Role: "user", Content: "  fix the parser  "}},
			want:     "fix the parser",
		},
		{
			name: "leading system and assistant messages are skipped",
			messages: []llm.Message{
				{Role: "system", Content: "sys"},
				{Role: "assistant", Content: "hi"},
				{Role: "user", Content: "line one\nline two"},
				{Role: "assistant", Content: "later"},
			},
			want: "line one line two",
		},
		{
			name: "empty user content is skipped",
			messages: []llm.Message{
				{Role: "user", Content: "   "},
				{Role: "user", Content: "the real one"},
			},
			want: "the real one",
		},
		{
			name:     "no messages",
			messages: nil,
			want:     "",
		},
		{
			name:     "only assistant messages",
			messages: []llm.Message{{Role: "assistant", Content: "hello"}},
			want:     "",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := file{Version: version, ID: "s1", WorkingDir: "/w", Messages: tc.messages}
			raw, err := json.Marshal(f)
			if err != nil {
				t.Fatal(err)
			}
			want := llm.SessionLabel(tc.messages)
			if want != tc.want {
				t.Fatalf("fixture: SessionLabel = %q, want %q", want, tc.want)
			}
			got := ""
			if m, ok := firstUserMessage(raw); ok {
				got = llm.SessionLabel([]llm.Message{m})
			}
			if got != want {
				t.Fatalf("firstUserMessage label = %q, want %q (the full-list rule)", got, want)
			}
		})
	}
}

// TestFirstUserMessageRejectsGarbage: a file that cannot be decoded this way
// reports ok=false (the caller keeps the stored label) instead of panicking
// or guessing.
func TestFirstUserMessageRejectsGarbage(t *testing.T) {
	for _, raw := range []string{
		"",
		"not json",
		"[]",
		`{"messages": "not an array"}`,
		`{"messages": [{"role": "user", "content": 5}]}`,
		`{"id": "x"`,
	} {
		if _, ok := firstUserMessage([]byte(raw)); ok {
			t.Fatalf("firstUserMessage(%q) reported a message", raw)
		}
	}
}

// TestLoadRawLabelMatchesTheFullDecode: the streaming decode returns exactly
// what decoding the whole file and taking SessionLabel returned, including
// when "messages" is preceded by the other snapshot fields.
func TestLoadRawLabelMatchesTheFullDecode(t *testing.T) {
	dir := t.TempDir()
	store := NewStoreWithOptions(true, StoreOptions{})
	snap := SessionSnapshot{
		WorkingDir: dir,
		Model:      "m",
		Messages: []llm.Message{
			{Role: "system", Content: "sys"},
			{Role: "user", Content: "first real message labeled\nwith a break"},
			{Role: "assistant", Content: "ok"},
		},
	}
	if err := store.Save("sess-label", snap); err != nil {
		t.Fatal(err)
	}
	got := store.loadRawLabel(dir, "sess-label")
	want := llm.SessionLabel(snap.Messages)
	if got != want {
		t.Fatalf("loadRawLabel = %q, want %q", got, want)
	}
}
