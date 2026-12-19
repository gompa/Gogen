package server

import (
	"context"
	"testing"
	"time"

	"gogen/internal/agent"
)

// TestCommandApproverFailClosedWithoutClients pins the safety property: with
// no attached client the blocked-command approval is denied immediately and
// never parked, so an unattended turn cannot hang on a prompt nobody sees.
func TestCommandApproverFailClosedWithoutClients(t *testing.T) {
	rt := newTestRuntime(t)
	ok, err := rt.commandApprover()(context.Background(), agent.CommandRequest{Command: "sudo id", Reason: "pat"})
	if err != nil || ok {
		t.Fatalf("approver = (%v,%v), want fail-closed false,nil", ok, err)
	}
	if n := parkedApprovalCount(rt); n != 0 {
		t.Fatalf("parked %d approvals, want 0 (must never park unattended)", n)
	}
}

// TestCommandApproverDetachedDuringRegistration pins the post-broadcast
// recheck: the last client can detach after the initial clientCount guard but
// before the request is registered, so the detach sweep misses it. Without the
// recheck the approver broadcasts to nobody and waits forever; with it the
// request is denied immediately (no hold) or after the hold expires.
func TestCommandApproverDetachedDuringRegistration(t *testing.T) {
	cases := []struct {
		name string
		hold time.Duration
	}{
		{name: "no hold denies", hold: 0},
		{name: "hold arms auto-deny", hold: 30 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt := newTestRuntime(t)
			rt.approvalHold = tc.hold
			ws := newFakeWSConn()
			// Unbuffered queue: the approval broadcast parks in writePrepared
			// after registration, giving the test a deterministic window to
			// simulate a detach sweep that already ran (and missed it).
			ws.sendQ = make(chan *wsOut)
			if !rt.attach(ws) {
				t.Fatal("attach refused")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			type result struct {
				approved bool
				err      error
			}
			done := make(chan result, 1)
			go func() {
				approved, err := rt.commandApprover()(ctx, agent.CommandRequest{Command: "rm -rf /", Reason: "pat"})
				done <- result{approved, err}
			}()

			waitFor(t, 2*time.Second, func() bool { return parkedApprovalCount(rt) == 1 })

			// Simulate the last client's detach sweep having completed before
			// registration: remove it from the client set directly (no sweep)
			// and release the parked broadcast.
			rt.clientsMu.Lock()
			delete(rt.clients, ws)
			rt.clientsMu.Unlock()
			close(ws.quit)

			select {
			case res := <-done:
				if res.err != nil {
					t.Fatalf("approver error = %v, want fail-closed (false, nil)", res.err)
				}
				if res.approved {
					t.Fatal("approver approved a request with nobody attached")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("command approver hung after the last client detached during registration")
			}
		})
	}
}

// TestCommandApproverRoundTrip pins the park → broadcast → complete path on
// the shared approvals map: a client-attached request is broadcast as a
// command_approval frame and resolved by completeApproval.
func TestCommandApproverRoundTrip(t *testing.T) {
	rt := newTestRuntime(t)
	ws := newFakeWSConn()
	rt.attach(ws)
	defer rt.detach(ws)

	done := make(chan struct{})
	var approved bool
	var aerr error
	go func() {
		approved, aerr = rt.commandApprover()(context.Background(), agent.CommandRequest{
			Command: "python -c 'print(1)'",
			Reason:  "pat",
		})
		close(done)
	}()

	id := parkedApprovalID(t, rt)

	got := false
	waitFor(t, time.Second, func() bool {
		for {
			select {
			case out := <-ws.sendQ:
				if out == nil || out.msg == nil {
					continue
				}
				m := *out.msg
				if m.Type == "command_approval" && m.ApprovalID == id {
					if m.Command != "python -c 'print(1)'" || m.Reason != "pat" {
						t.Errorf("command_approval payload = %+v", m)
					}
					got = true
					return true
				}
			default:
				return false
			}
		}
	})
	if !got {
		t.Fatal("no command_approval broadcast")
	}

	rt.completeApproval(id, true)
	select {
	case <-done:
		if aerr != nil || !approved {
			t.Fatalf("approver = (%v,%v), want true,nil", approved, aerr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("approver did not resolve after completeApproval")
	}
}
