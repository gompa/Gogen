package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeShellProc is a shellProcess whose stdout the test feeds in controlled
// chunks, so the poll loop can be made to observe a marker line mid-arrival.
type fakeShellProc struct {
	stdinW   *lockedBuffer
	stdoutR  *io.PipeReader
	pw       *io.PipeWriter
	killOnce sync.Once
}

func newFakeShellProc() *fakeShellProc {
	pr, pw := io.Pipe()
	return &fakeShellProc{
		stdinW:  &lockedBuffer{},
		stdoutR: pr,
		pw:      pw,
	}
}

func (f *fakeShellProc) process() *shellProcess {
	return &shellProcess{
		stdin:  f.stdinW,
		stdout: f.stdoutR,
		wait:   func() error { return nil },
		kill:   func() { f.killOnce.Do(func() { f.pw.Close() }) },
	}
}

// write appends a chunk to the shell's output stream.
func (f *fakeShellProc) write(t *testing.T, s string) {
	t.Helper()
	if _, err := io.WriteString(f.pw, s); err != nil {
		t.Fatalf("write shell output: %v", err)
	}
}

// lockedBuffer is a concurrency-safe bytes.Buffer (Run writes the command to
// stdin from its own goroutine while the test reads the capture).
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) Close() error { return nil }

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// startFakeShell builds a persistentShell wired to the fake process and starts
// its read loop, mirroring newPersistentShell.
func startFakeShell(t *testing.T) (*persistentShell, *fakeShellProc) {
	t.Helper()
	f := newFakeShellProc()
	s := &persistentShell{proc: f.process()}
	go s.readLoop()
	t.Cleanup(func() { f.pw.Close() })
	return s, f
}

// waitForMarker waits until Run has written the command line to the shell's
// stdin and extracts the random completion marker from it. Run writes
// `<command>\nprintf '\n<marker>:%d:%s\n' "$?" "$PWD"\n`.
func waitForMarker(t *testing.T, f *fakeShellProc) string {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if s := f.stdinW.String(); strings.Contains(s, "printf '\\n") {
			rest := s[strings.Index(s, "printf '\\n")+len("printf '\\n"):]
			end := strings.IndexByte(rest, ':')
			if end < 0 {
				t.Fatalf("marker line not fully written: %q", s)
			}
			return rest[:end]
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("Run never wrote the command to the shell stdin")
	return ""
}

type runResult struct {
	out  string
	code int
	pwd  string
	err  error
}

// runAsync starts s.Run in a goroutine and returns its result channel.
func runAsync(s *persistentShell, timeout time.Duration) <-chan runResult {
	ch := make(chan runResult, 1)
	go func() {
		out, code, pwd, err := s.Run(context.Background(), "echo hi", timeout)
		ch <- runResult{out, code, pwd, err}
	}()
	return ch
}

// TestPersistentShellRunParsesMarkerSplitAcrossPolls pins the split-marker
// fix: the read loop appends in chunks, so a 20 ms poll can observe the
// completion marker with its ":<code>:<pwd>\n" payload still missing. The
// scan must rescan from the marker start until the line completes — the
// tail overlap alone starts past the marker, so the completed line would
// never be parsed and Run would time out (killing the shell) for a command
// that already succeeded.
func TestPersistentShellRunParsesMarkerSplitAcrossPolls(t *testing.T) {
	s, f := startFakeShell(t)
	// Generous timeout: the fixed code returns in ~100 ms; a regression that
	// loses the marker burns the full timeout before failing the test.
	result := runAsync(s, 3*time.Second)

	marker := waitForMarker(t, f)
	// Chunk 1: command output ending with the marker itself — the payload
	// (":<code>:<pwd>\n") has not arrived yet.
	f.write(t, "output before\n"+marker)
	// Let several 20 ms polls observe the incomplete marker line.
	time.Sleep(100 * time.Millisecond)
	// Chunk 2: the rest of the completion line.
	f.write(t, ":7:/tmp\n")

	select {
	case res := <-result:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.out != "output before" {
			t.Errorf("out = %q, want %q", res.out, "output before")
		}
		if res.code != 7 {
			t.Errorf("code = %d, want 7", res.code)
		}
		if res.pwd != "/tmp" {
			t.Errorf("pwd = %q, want %q", res.pwd, "/tmp")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

// TestPersistentShellRunFalsePositiveMarkerDoesNotWedge covers the other side
// of the discriminator: a marker occurrence whose line IS complete but does
// not parse (embedded in the command's output) must be skipped past — not
// rescanned forever — and the real completion line after it must still be
// found and parsed.
func TestPersistentShellRunFalsePositiveMarkerDoesNotWedge(t *testing.T) {
	s, f := startFakeShell(t)
	result := runAsync(s, 3*time.Second)

	marker := waitForMarker(t, f)
	// One chunk: a false occurrence (complete line, invalid payload) between
	// output and the real completion line.
	f.write(t, "noise "+marker+" embedded\n"+marker+":3:/pwd\n")

	select {
	case res := <-result:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		want := "noise " + marker + " embedded"
		if res.out != want {
			t.Errorf("out = %q, want %q", res.out, want)
		}
		if res.code != 3 {
			t.Errorf("code = %d, want 3", res.code)
		}
		if res.pwd != "/pwd" {
			t.Errorf("pwd = %q, want %q", res.pwd, "/pwd")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}

// TestPersistentShellRunSingleChunk is the regression guard for the ordinary
// path: output and the full completion line arrive together and Run returns
// immediately with the parsed result.
func TestPersistentShellRunSingleChunk(t *testing.T) {
	s, f := startFakeShell(t)
	result := runAsync(s, 3*time.Second)

	marker := waitForMarker(t, f)
	f.write(t, fmt.Sprintf("done\n%s:0:/home\n", marker))

	select {
	case res := <-result:
		if res.err != nil {
			t.Fatalf("Run: %v", res.err)
		}
		if res.out != "done" || res.code != 0 || res.pwd != "/home" {
			t.Errorf("Run = (%q, %d, %q), want (\"done\", 0, \"/home\")", res.out, res.code, res.pwd)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return")
	}
}
