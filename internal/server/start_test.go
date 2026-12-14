package server

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestStartShutsDownOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	s := &Server{}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- s.Start(ctx, addr)
	}()

	// Wait until the listener is up.
	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server did not start listening: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Start returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Start did not return after cancel")
	}
}

// TestListenReportsEphemeralPort pins what the Listen/Serve split is for: a
// ":0" bind reports the port the kernel actually assigned, so a caller can
// print a usable URL (and the tunnel can dial the bound address) instead of
// the configured 0.
func TestListenReportsEphemeralPort(t *testing.T) {
	s := &Server{}
	ln, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = ln.Close() }()

	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("bound addr %q: %v", ln.Addr().String(), err)
	}
	if host != "127.0.0.1" {
		t.Errorf("host = %q, want 127.0.0.1", host)
	}
	if port == "" || port == "0" {
		t.Errorf("port = %q, want the kernel-assigned port", port)
	}
}

// TestListenRejectsNonLoopbackWithoutToken pins the bind policy on Listen:
// moving it out of Start must not let an unauthenticated non-loopback bind
// through, and the failure must happen before anything is listening.
func TestListenRejectsNonLoopbackWithoutToken(t *testing.T) {
	ln, err := (&Server{}).Listen("0.0.0.0:0")
	if err == nil {
		_ = ln.Close()
		t.Fatal("Listen on a non-loopback address without an auth token succeeded")
	}
	if ln != nil {
		t.Fatal("Listen returned a listener alongside an error")
	}
}

// TestServeOnListenerShutsDownOnCancel pins Serve: it serves on the listener
// it was given (so the caller owns the address) and returns nil on cancel,
// closing the listener rather than leaking it.
func TestServeOnListenerShutsDownOnCancel(t *testing.T) {
	s := &Server{}
	ln, err := s.Listen("127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	addr := ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- s.Serve(ctx, ln) }()

	deadline := time.Now().Add(2 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 50*time.Millisecond)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("Serve did not accept connections on %s: %v", addr, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not return after cancel")
	}

	// Serve owns the listener: after it returns nothing may accept on it.
	if c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err == nil {
		_ = c.Close()
		t.Fatal("listener still accepting after Serve returned")
	}
}
