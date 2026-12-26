package daemon

import (
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"lanatt/internal/claims"
	"lanatt/internal/wire"
)

type chanListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newChanListener() *chanListener {
	return &chanListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *chanListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *chanListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *chanListener) Addr() net.Addr { return &net.UnixAddr{Name: "test", Net: "unix"} }

func TestServeWaitsForInFlightConnections(t *testing.T) {
	s := reserveServer(t)
	s.conns = make(chan struct{}, 1)
	ln := newChanListener()

	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()

	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()
	ln.conns <- serverConn
	_ = ln.Close()

	// The synchronous pipe blocks serveConn on writing its response until the client reads.
	select {
	case err := <-done:
		t.Fatalf("Serve returned while connection was still in flight: %v", err)
	case <-time.After(50 * time.Millisecond):
	}

	if _, err := io.ReadAll(clientConn); err != nil {
		t.Fatalf("read response: %v", err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after in-flight connection finished")
	}
}

func TestDetachCleansUpAfterDirSyncError(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"))
	s.saveState = func(string, claims.State) error {
		return fmt.Errorf("%w: injected", claims.ErrDirSync)
	}
	if err := s.detach(1000, "c1"); err != nil {
		t.Fatalf("detach returned error on post-rename dir sync failure: %v", err)
	}
	if len(s.state.Claims) != 0 {
		t.Fatalf("claims not updated in memory: %v", s.state.Claims)
	}
	if !s.degraded {
		t.Fatal("server not marked degraded after dir sync failure")
	}
	if !slices.Equal(*removed, []string{"tok1"}) || s.held[1] != nil {
		t.Fatalf("removed=%v held=%v", *removed, s.held)
	}
}

func TestDetachKeepsStateOnPreRenameSaveError(t *testing.T) {
	s, _, removed := heldServer(t, heldClaim("c1", "tok1"))
	s.saveState = func(string, claims.State) error {
		return errors.New("disk full")
	}
	if err := s.detach(1000, "c1"); err == nil {
		t.Fatal("detach succeeded despite pre-rename save error")
	}
	if len(s.state.Claims) != 1 {
		t.Fatalf("claims dropped despite failed save: %v", s.state.Claims)
	}
	if len(*removed) != 0 || s.held[1] == nil {
		t.Fatalf("device cleaned up despite failed save: removed=%v held=%v", *removed, s.held)
	}
}

func TestServeDropsExcessConnectionsWithoutBlockingAccept(t *testing.T) {
	s := reserveServer(t)
	s.conns = make(chan struct{}, 1)
	ln := newChanListener()

	done := make(chan error, 1)
	go func() { done <- s.Serve(ln) }()

	// Occupy the single connection slot with a blocked pipe.
	s1, c1 := net.Pipe()
	defer c1.Close()
	ln.conns <- s1
	// Wait until the worker holds the slot.
	deadline := time.Now().Add(time.Second)
	for len(s.conns) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}

	// Second connection must be rejected immediately without blocking Serve.
	s2, c2 := net.Pipe()
	defer c2.Close()
	ln.conns <- s2
	_ = c2.SetReadDeadline(time.Now().Add(time.Second))
	if b, err := io.ReadAll(c2); err != nil || len(b) != 0 {
		t.Fatalf("saturated conn: got %q, err=%v; want immediate close", b, err)
	}

	_ = ln.Close()
	_, _ = io.ReadAll(c1)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Serve returned error: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Serve did not exit cleanly after closing listener")
	}
}

func TestValidateContainerID(t *testing.T) {
	cases := map[string]struct {
		id      string
		wantErr bool
	}{
		"valid":      {"c1-abc_123", false},
		"max length": {strings.Repeat("a", maxIDLen), false},
		"empty":      {"", true},
		"too long":   {strings.Repeat("a", maxIDLen+1), true},
		"newline":    {"c1\nfake", true},
		"nul byte":   {"c1\x00", true},
		"del char":   {"c1\x7f", true},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if err := validateContainerID(c.id); (err != nil) != c.wantErr {
				t.Errorf("validateContainerID(%q) err=%v, wantErr=%v", c.id, err, c.wantErr)
			}
		})
	}
}

func TestHandleRejectsOversizedAttachButDetachesLegacyClaim(t *testing.T) {
	legacyID := strings.Repeat("x", maxIDLen+1)
	s, _, removed := heldServer(t, heldClaim(legacyID, "tok1"))

	if err := s.handle(1000, wire.Request{Op: wire.OpAttach, ID: legacyID}); err == nil {
		t.Fatal("attach accepted oversized container id")
	}
	if err := s.handle(1000, wire.Request{Op: wire.OpDetach, ID: legacyID}); err != nil {
		t.Fatalf("detach rejected legacy oversized container id: %v", err)
	}
	if len(s.state.Claims) != 0 || !slices.Equal(*removed, []string{"tok1"}) || s.held[1] != nil {
		t.Fatalf("legacy claim not cleaned up: claims=%v removed=%v held=%v", s.state.Claims, *removed, s.held)
	}
}
